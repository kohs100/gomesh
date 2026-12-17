#!/usr/bin/env bash
# Build gomesh from this checkout and roll it out over ssh, one host at a
# time: upload, keep the old binary as gomesh.prev, restart the daemon,
# check it, and roll back and stop at the first host that fails.
# Daemon hosts also get the dashboard binary, /opt/gomesh/bin/gomesh-dash
# (previous one kept as gomesh-dash.prev); nothing is started or restarted
# for it, a running dashboard keeps its old binary until restarted.
#
#   deploy/rollout.sh [--force] [--hosts FILE] [host ...]
#
# If config/<host>.yaml exists next to FILE, it becomes the host's
# ~/.config/gomesh/config.yaml (old one kept as config.yaml.prev, put back
# on rollback). A host whose binary and config are both current is skipped
# unless --force.
#
# Hosts come from the arguments, else from FILE (default deploy/hosts, one
# ssh alias per line, '#' comments). A line may add a mode:
#   oci                daemon host: ssh as gomesh, /opt/gomesh/bin/gomesh,
#                      user unit gomesh.service (deploy/install-root.sh)
#   dsm nodaemon       --nodaemon host: ssh as the alias's own user,
#                      ~/bin/gomesh, no daemon
# Arguments take the mode from the hosts file, else daemon.
#
# A daemon with open sessions (a borg backup, an ssh login) is not
# restarted: the script waits up to --wait seconds (default 300) for them to
# end, then skips the host and lists it at the end (exit status 3).
#
# GOMESH_SSH_KEY: identity file for the gomesh account (optional).
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
hosts_file=$root/deploy/hosts
force=0
wait_limit=300
skipped=()
args=()
while [ $# -gt 0 ]; do
	case $1 in
	--force) force=1 ;;
	--hosts) hosts_file=$2; shift ;;
	--wait) wait_limit=$2; shift ;;
	-h | --help) sed -n '2,27p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	-*) echo "unknown option $1" >&2; exit 2 ;;
	*) args+=("$1") ;;
	esac
	shift
done

declare -A mode
order=()
if [ -f "$hosts_file" ]; then
	while read -r host host_mode _; do
		case $host in '' | '#'*) continue ;; esac
		mode[$host]=${host_mode:-daemon}
		order+=("$host")
	done <"$hosts_file"
fi
if [ ${#args[@]} -gt 0 ]; then
	order=("${args[@]}")
fi
if [ ${#order[@]} -eq 0 ]; then
	echo "no hosts: pass them as arguments or list them in $hosts_file" >&2
	exit 2
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

remote() { # host cmd...
	local host=$1; shift
	if [ "${mode[$host]:-daemon}" = nodaemon ]; then
		ssh -n -o BatchMode=yes -o ConnectTimeout=10 "$host" "$@"
	else
		ssh -n -o BatchMode=yes -o ConnectTimeout=10 -o User=gomesh \
			${GOMESH_SSH_KEY:+-i "$GOMESH_SSH_KEY" -o IdentitiesOnly=yes} "$host" "$@"
	fi
}
upload() { # host cmd < file
	local host=$1; shift
	if [ "${mode[$host]:-daemon}" = nodaemon ]; then
		ssh -o BatchMode=yes -o ConnectTimeout=10 "$host" "$@"
	else
		ssh -o BatchMode=yes -o ConnectTimeout=10 -o User=gomesh \
			${GOMESH_SSH_KEY:+-i "$GOMESH_SSH_KEY" -o IdentitiesOnly=yes} "$host" "$@"
	fi
}

build() { # goarch [command] -> path
	local cmd=${2:-gomesh}
	local out=$work/$cmd-$1
	if [ ! -f "$out" ]; then
		(cd "$root" && GOOS=linux GOARCH=$1 CGO_ENABLED=0 go build -trimpath -o "$out" "./cmd/$cmd")
	fi
	echo "$out"
}

# Put the dashboard binary on a daemon host if it differs. Independent of
# the daemon's restart, so open sessions do not hold it back.
dash_binary() { # host arch
	local host=$1 file want have dbin=/opt/gomesh/bin/gomesh-dash
	file=$(build "$2" gomesh-dash)
	want=$(sha256sum "$file" | cut -d' ' -f1)
	have=$(remote "$host" "sha256sum $dbin 2>/dev/null | cut -d' ' -f1" || true)
	if [ "$have" = "$want" ] && [ $force = 0 ]; then
		return
	fi
	upload "$host" "bin=$dbin; cat > \$bin.new && chmod 0755 \$bin.new && { [ ! -e \$bin ] || cp -p \$bin \$bin.prev; } && mv \$bin.new \$bin" <"$file"
	echo "$host: gomesh-dash ${want:0:12} installed"
}

commit=$(git -C "$root" describe --always --dirty)
echo "rolling out $commit to: ${order[*]}"

# Daemon check, run on the host: the unit stays active with no restarts
# and the daemon answers status over its control socket.
check='
sleep 4
state=$(systemctl --user is-active gomesh || true)
restarts=$(systemctl --user show gomesh -p NRestarts --value)
status=$(timeout 15 "$bin" status 2>/dev/null | tr -d "\n" | grep -o "\"registry_revision\": *[0-9]*" | head -1 || true)
echo "$state restarts=$restarts ${status:-no status}"
[ "$state" = active ] && [ "$restarts" = 0 ] && [ -n "$status" ]'

# Sessions open on the daemon, run on the host (0 if it does not answer).
sessions='
timeout 15 "$bin" status 2>/dev/null | tr -d " \n" | grep -o "\"active_sessions_by_hop_count\":\[[0-9,]*\]" | grep -o "[0-9][0-9]*" | awk "{s+=\$1} END {print s+0}"'

for host in "${order[@]}"; do
	m=${mode[$host]:-daemon}
	if [ "$m" = nodaemon ]; then bin='~/bin/gomesh'; else bin=/opt/gomesh/bin/gomesh; fi
	case $(remote "$host" uname -m) in
	x86_64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) echo "$host: unsupported architecture" >&2; exit 1 ;;
	esac
	if [ "$m" != nodaemon ]; then
		dash_binary "$host" "$arch"
	fi
	file=$(build "$arch")
	want=$(sha256sum "$file" | cut -d' ' -f1)
	have=$(remote "$host" "sha256sum $bin 2>/dev/null | cut -d' ' -f1" || true)
	config=$(dirname "$hosts_file")/config/$host.yaml
	cfg='~/.config/gomesh/config.yaml' # expanded on the host
	config_changed=0
	if [ -f "$config" ] && ! remote "$host" "cat $cfg 2>/dev/null" | cmp -s - "$config"; then
		config_changed=1
	fi
	if [ "$have" = "$want" ] && [ $config_changed = 0 ] && [ $force = 0 ]; then
		echo "$host: already ${want:0:12}, config current, skipped"
		continue
	fi
	if [ "$m" != nodaemon ]; then
		waited=0
		while open=$(remote "$host" "bin=$bin; $sessions") && [ "${open:-0}" -gt 0 ]; do
			if [ $waited -ge "$wait_limit" ]; then break; fi
			[ $waited = 0 ] && echo "$host: $open open session(s); waiting up to ${wait_limit}s"
			sleep 10
			waited=$((waited + 10))
		done
		if [ "${open:-0}" -gt 0 ]; then
			echo "$host: still $open open session(s); skipped (rerun later)"
			skipped+=("$host")
			continue
		fi
	fi
	upload "$host" "bin=$bin; cat > \$bin.new && chmod 0755 \$bin.new && { [ ! -e \$bin ] || cp -p \$bin \$bin.prev; } && mv \$bin.new \$bin" <"$file"
	if [ $config_changed = 1 ]; then
		upload "$host" "cfg=$cfg; umask 077; cat > \$cfg.new && { [ ! -e \$cfg ] || cp -p \$cfg \$cfg.prev; } && mv \$cfg.new \$cfg" <"$config"
		echo "$host: config updated from $config"
	fi
	if [ "$m" = nodaemon ]; then
		echo "$host: ${want:0:12} ($arch), $(remote "$host" "$bin 2>&1 | head -1 | cut -c1-40")"
		continue
	fi
	if remote "$host" "bin=$bin; systemctl --user restart gomesh && $check"; then
		echo "$host: ${want:0:12} ($arch) ok"
		continue
	fi
	echo "$host: new build failed its check; rolling back" >&2
	restore="mv \$bin.prev \$bin"
	if [ $config_changed = 1 ]; then restore="$restore && mv $cfg.prev $cfg"; fi
	remote "$host" "bin=$bin; $restore && systemctl --user restart gomesh && $check" >&2 || true
	exit 1
done
if [ ${#skipped[@]} -gt 0 ]; then
	echo "skipped with open sessions: ${skipped[*]}" >&2
	exit 3
fi
