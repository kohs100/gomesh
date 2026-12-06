package mesh

import (
	"context"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type process struct {
	input, output *os.File
	cancel        context.CancelFunc
	done          chan struct{}
	closeInput    func() error
}

func startProcess(parent context.Context, command []string, stderr io.Writer) (*process, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	childInput, input, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer childInput.Close()
	output, childOutput, err := os.Pipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	defer childOutput.Close()

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = childInput, childOutput, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		input.Close()
		output.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	p := &process{input: input, output: output, cancel: cancel, done: make(chan struct{}), closeInput: sync.OnceValue(input.Close)}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	go func() {
		defer close(p.done)
		<-ctx.Done()
		p.closeInput()
		p.output.Close()
		group := -cmd.Process.Pid
		if syscall.Kill(group, syscall.SIGTERM) == nil {
			timer := time.NewTicker(50 * time.Millisecond)
			defer timer.Stop()
			deadline := time.NewTimer(2 * time.Second)
			defer deadline.Stop()
		wait:
			for {
				select {
				case <-timer.C:
					if syscall.Kill(group, 0) == syscall.ESRCH {
						break wait
					}
				case <-deadline.C:
					_ = syscall.Kill(group, syscall.SIGKILL)
					break wait
				}
			}
		}
		<-exited
	}()
	return p, nil
}

func (p *process) Read(b []byte) (int, error) { return p.output.Read(b) }

func (p *process) Write(b []byte) (int, error) { return p.input.Write(b) }

func (p *process) CloseWrite() error { return p.closeInput() }

func (p *process) Close() error {
	p.cancel()
	p.closeInput()
	p.output.Close()
	<-p.done
	return nil
}
