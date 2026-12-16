package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

const maxRegistrySize = 4 << 20

type Session struct {
	SourcePeer peer.ID
	TargetPeer peer.ID
	Path       []peer.ID
	Close      func() error
}

type FetchStatus struct {
	StartedFromCache bool
	LastSuccess      time.Time
	LastAttempt      time.Time
	LastError        string // of the last attempt; empty when it succeeded
}

type Store struct {
	source, cache string
	self          peer.ID
	key           crypto.PrivKey // opens sealed registries; nil: plaintext only
	client        *http.Client
	current       atomic.Pointer[Registry]
	refreshMu     sync.Mutex
	mu            sync.Mutex
	status        FetchStatus
	sessions      map[*Session]struct{}
}

// Option configures Open.
type Option func(*Store)

// WithIdentity lets the store open registries sealed to this node (see
// Seal) with its identity key.
func WithIdentity(key crypto.PrivKey) Option { return func(s *Store) { s.key = key } }

// Open loads the registry for the node whose peer ID is self. The node
// finds its own entry by peer ID; its local config names no alias. The
// cache always holds the plaintext registry.
func Open(ctx context.Context, source, cache string, self peer.ID, options ...Option) (*Store, error) {
	if source == "" || cache == "" {
		return nil, errors.New("registry source and cache are required")
	}
	if strings.Contains(source, "://") {
		u, err := url.Parse(source)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			return nil, errors.New("registry URL must use HTTPS")
		}
	} else if sourcePath, err := filepath.Abs(source); err == nil {
		if cachePath, err := filepath.Abs(cache); err == nil && sourcePath == cachePath {
			return nil, errors.New("registry source and cache must be separate files")
		}
	}
	s := &Store{
		source: source, cache: cache, self: self,
		sessions: make(map[*Session]struct{}),
		client: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Scheme != "https" || len(via) >= 10 {
					return errors.New("registry redirect rejected")
				}
				return nil
			},
		},
	}
	for _, option := range options {
		option(s)
	}
	cached, cacheErr := readFile(cache)
	if cacheErr == nil {
		var r *Registry
		r, cacheErr = Parse(cached)
		if cacheErr == nil {
			cacheErr = s.checkLocal(r, nil)
			if cacheErr == nil {
				s.current.Store(r)
			}
		}
	}
	if err := s.refresh(ctx, nil, true); err != nil {
		if s.Snapshot() == nil || ctx.Err() != nil {
			if cacheErr != nil {
				err = errors.Join(err, fmt.Errorf("registry cache: %w", cacheErr))
			}
			return nil, err
		}
		s.status.StartedFromCache = true
	}
	return s, nil
}

func (s *Store) Snapshot() *Registry { return s.current.Load() }

// Source is where the registry is fetched from (a file or https URL).
func (s *Store) Source() string { return s.source }

func (s *Store) Status() FetchStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *Store) fetch(ctx context.Context) ([]byte, error) {
	if !strings.Contains(s.source, "://") {
		return readFile(s.source)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.source, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry fetch returned %s", resp.Status)
	}
	return readBounded(resp.Body)
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f)
}

func readBounded(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxRegistrySize+1))
	if len(data) > maxRegistrySize {
		return nil, errors.New("registry exceeds size limit")
	}
	return data, err
}

func (s *Store) checkLocal(next, previous *Registry) error {
	alias, ok := next.Alias(s.self)
	if !ok {
		return fmt.Errorf("this node's peer ID %s is not in the registry", s.self)
	}
	if previous != nil {
		before, _ := previous.Alias(s.self)
		if previous.doc.Nodes[before].IPv6 != next.doc.Nodes[alias].IPv6 {
			return errors.New("local overlay address changed; restart required")
		}
	}
	return nil
}

// Self returns this node's alias and entry in the current registry. The
// alias may change between registry revisions (a rename); the entry is
// always found, since a registry without this node is never accepted.
func (s *Store) Self() (string, Node) {
	r := s.Snapshot()
	alias, _ := r.Alias(s.self)
	node, _ := r.Node(alias)
	return alias, node
}

// Refresh serializes fetches and persists an accepted revision before publishing it.
// closePeer and session Close callbacks must not call back into Store.
func (s *Store) Refresh(ctx context.Context, closePeer func(peer.ID) error) error {
	return s.refresh(ctx, closePeer, false)
}

func (s *Store) refresh(ctx context.Context, closePeer func(peer.ID) error, starting bool) (err error) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	accepted := false
	defer func() {
		// Errors from closing revoked sessions come after the new
		// revision was accepted: the fetch itself succeeded.
		s.mu.Lock()
		s.status.LastAttempt, s.status.LastError = time.Now(), ""
		if err != nil && !accepted {
			s.status.LastError = err.Error()
		}
		s.mu.Unlock()
	}()
	data, err := s.fetch(ctx)
	if err != nil {
		return err
	}
	if data, err = unseal(data, s.key); err != nil {
		return err
	}
	next, err := Parse(data)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	previous := s.Snapshot()
	if previous != nil {
		switch {
		case next.Revision() < previous.Revision():
			return fmt.Errorf("registry rollback from %d to %d", previous.Revision(), next.Revision())
		case next.Revision() == previous.Revision():
			if !reflect.DeepEqual(next.doc, previous.doc) {
				return fmt.Errorf("registry revision %d conflict", next.Revision())
			}
			s.mu.Lock()
			s.status.LastSuccess = time.Now()
			s.mu.Unlock()
			accepted = true
			return nil
		}
	}
	localBaseline := previous
	if starting {
		localBaseline = nil
	}
	if err := s.checkLocal(next, localBaseline); err != nil {
		return err
	}
	if err := writeCache(s.cache, next.content); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.current.Store(next)
	s.status.LastSuccess = time.Now()
	accepted = true
	if previous == nil {
		return nil
	}
	var revokeErr error
	for id := range previous.aliases {
		if !next.HasPeer(id) && closePeer != nil {
			revokeErr = errors.Join(revokeErr, closePeer(id))
		}
	}
	for session := range s.sessions {
		if !hasSessionPeers(next, session) {
			delete(s.sessions, session)
			revokeErr = errors.Join(revokeErr, session.Close())
		}
	}
	return revokeErr
}

func hasSessionPeers(r *Registry, session *Session) bool {
	return r.HasPeer(session.SourcePeer) && r.HasPeer(session.TargetPeer) &&
		!slices.ContainsFunc(session.Path, func(id peer.ID) bool { return !r.HasPeer(id) })
}

// Admit runs the policy check and records the session against the same snapshot.
// Close aborts the underlying session and must not call back into Store.
func (s *Store) Admit(session Session, check func(*Registry) error) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.Snapshot()
	if session.Close == nil || !hasSessionPeers(r, &session) {
		return nil, errors.New("invalid session or unregistered peer")
	}
	if check != nil {
		if err := check(r); err != nil {
			return nil, err
		}
	}
	session.Path = slices.Clone(session.Path)
	s.sessions[&session] = struct{}{}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.sessions, &session)
	}, nil
}

func writeCache(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".registry-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

type SessionView struct {
	Source peer.ID   `json:"source"`
	Target peer.ID   `json:"target"`
	Path   []peer.ID `json:"relays,omitempty"`
}

// SessionStatus counts active sessions by relay count (index 0 = direct,
// trailing empty buckets omitted) and lists up to limit forwarded ones.
func (s *Store) SessionStatus(limit int) ([]int, []SessionView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := []int{0}
	var forwarded []SessionView
	var truncated bool
	for session := range s.sessions {
		hops := len(session.Path)
		for len(counts) <= hops {
			counts = append(counts, 0)
		}
		counts[hops]++
		if hops == 0 {
			continue
		}
		if len(forwarded) >= limit {
			truncated = true
			continue
		}
		forwarded = append(forwarded, SessionView{session.SourcePeer, session.TargetPeer, slices.Clone(session.Path)})
	}
	return counts, forwarded, truncated
}
