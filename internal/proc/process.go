// Package proc defines the lifecycle of an encoder run.
package proc

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrStdinClosed is returned when writing to a closed stdin.
var ErrStdinClosed = errors.New("stdin closed")

// Process is an encoder run whose Wait method can be called repeatedly.
type Process interface {
	WriteStdin(data []byte) (int, error)
	CloseStdin()
	Wait() error
	EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func())
	Cancel(cause error)
	Context() context.Context
	Stdout() io.Reader
	Kill() error
}

// AsProcess converts a constructor result to a [Process], returning a nil interface on error.
func AsProcess[P Process](p P, err error) (Process, error) {
	if err != nil {
		return nil, err
	}
	return p, nil
}

// Escalate waits for done, calling signal after signalTimeout and kill after a further killTimeout.
func Escalate(done <-chan struct{}, signalTimeout, killTimeout time.Duration, signal, kill func()) {
	select {
	case <-done:
		return
	case <-time.After(signalTimeout):
		signal()
	}
	select {
	case <-done:
		return
	case <-time.After(killTimeout):
		kill()
	}
	<-done
}

// WaitEscalating waits for p with timed escalation and returns its final error.
func WaitEscalating(p Process, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error {
	done := make(chan struct{})
	go func() { _ = p.Wait(); close(done) }()
	p.EscalateUntil(done, signalTimeout, killTimeout, onSignal, onKill)
	return p.Wait()
}
