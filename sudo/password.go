package sudo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/k0sproject/rig/v2/cmd"
	"github.com/k0sproject/rig/v2/protocol"
	"github.com/k0sproject/rig/v2/sh"
	"github.com/k0sproject/rig/v2/sh/shellescape"
)

var (
	// ErrPasswordRejected is returned when sudo asks for the password again after
	// it has been given one.
	ErrPasswordRejected = errors.New("sudo password rejected")

	// ErrInvalidPassword is returned for a password that can not be passed to sudo.
	ErrInvalidPassword = errors.New("sudo password must not be empty or contain line breaks")
)

// PasswordProvider returns a RunnerProvider for users whose sudo asks for a
// password. Pass it to rig.WithSudoProvider.
//
// Root users and Windows hosts are handled as they are by DefaultRegistry. A user who does not need the password can still be given one:
// it is only sent when sudo asks for it. When sudo with a password does not work
// for a reason other than the password being wrong, the methods in
// DefaultRegistry are tried.
//
// The password travels over the command's stdin and never appears on a command
// line, where other users of the host could see it.
func PasswordProvider(password string) RunnerProvider {
	unmodified := NewRegistry()
	RegisterUID0Noop(unmodified)

	return func(runner cmd.Runner) (cmd.Runner, error) {
		if runner.IsWindows() {
			return DefaultRegistry().Get(runner)
		}
		if noop, err := unmodified.Get(runner); err == nil {
			return noop, nil
		}
		if password == "" || strings.ContainsAny(password, "\r\n\x00") {
			return nil, ErrInvalidPassword
		}

		starter := newPasswordStarter(runner, password)
		sudoRunner := cmd.NewExecutor(starter, starter.decorate)
		// Ungated for the same reason as the probe in RegisterSudo.
		err := sudoRunner.Exec(`[ "$(id -u)" = 0 ]`, cmd.Ungated())
		if err == nil {
			return sudoRunner, nil
		}
		// Every further attempt with a wrong password counts towards an account
		// lockout, and no other method is going to accept it.
		if errors.Is(err, ErrPasswordRejected) {
			return nil, err //nolint:wrapcheck // Provider adds the context
		}
		fallback, fallbackErr := DefaultRegistry().Get(runner)
		if fallbackErr != nil {
			return nil, fmt.Errorf("%w: sudo with password: %w", fallbackErr, err)
		}
		return fallback, nil
	}
}

// passwordStarter starts sudo commands and answers their password prompt.
//
// The password and the command's own input share one stream, so each may only be
// sent when the right reader is on the other end. sudo is told to use a prompt
// with a random token in it, and the elevated shell prints a marker with the same
// token before it runs the command. The password is sent when the prompt shows
// up and the input when the marker does. Unlike sudo's own prompt, neither
// depends on the locale or can be mistaken for something a command printed.
//
// It is not a [cmd.Executor], so what the runner underneath adds to a command,
// such as an imposed shell, is missing from the command in logs and in what a
// [cmd.CommandGate] is shown.
type passwordStarter struct {
	runner   cmd.Runner
	password string
	prompt   string
	ready    string
}

func newPasswordStarter(runner cmd.Runner, password string) *passwordStarter {
	token := make([]byte, 16)
	_, _ = rand.Read(token) // never fails, see crypto/rand
	id := hex.EncodeToString(token)
	return &passwordStarter{
		runner:   runner,
		password: password,
		prompt:   "[sudo via rig, key=" + id + "] password:",
		ready:    "rig-sudo-ready-" + id,
	}
}

// decorate is the DecorateFunc that pairs with StartProcess.
func (s *passwordStarter) decorate(command string) string {
	return "sudo -S -p " + shellescape.Quote(s.prompt) + " -- " + sh.Shell("echo "+s.ready+" >&2; "+command)
}

// IsWindows returns false, PasswordProvider does not use this on Windows.
func (s *passwordStarter) IsWindows() bool { return false }

// String returns the string representation of the underlying runner.
func (s *passwordStarter) String() string { return s.runner.String() }

// StartProcess starts a command formatted by decorate.
func (s *passwordStarter) StartProcess(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) (protocol.Waiter, error) {
	// An OS pipe rather than an io.Pipe: os/exec, which the OpenSSH protocol
	// uses, hands a file to the child as it is but copies any other reader in a
	// goroutine that its Wait waits for. That would never return for a sudo that
	// exits without reading its input.
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create sudo input pipe: %w", err)
	}
	if stderr == nil {
		stderr = io.Discard
	}
	session := &passwordSession{
		starter: s,
		stdin:   stdin,
		stderr:  stderr,
		pipeR:   pipeR,
		pipeW:   pipeW,
		done:    make(chan struct{}),
	}
	session.waiter, err = s.runner.StartProcess(ctx, command, pipeR, stdout, session)
	if err != nil {
		session.close()
		return nil, fmt.Errorf("start sudo: %w", err)
	}
	return session, nil
}

// passwordSession is a single sudo command. It is the command's stderr, where
// both the prompt and the marker arrive, and its waiter.
type passwordSession struct {
	starter *passwordStarter
	waiter  protocol.Waiter
	stdin   io.Reader
	stderr  io.Writer
	pipeR   *os.File
	pipeW   *os.File
	done    chan struct{}

	closeOnce sync.Once

	// mu is never held while writing to stderr: a caller that has stopped
	// reading it must not keep Wait from returning once the context is done.
	mu       sync.Mutex
	pending  []byte // stderr received before the marker
	prompts  int
	ready    bool
	rejected bool
	inputErr error
}

// Write receives the command's stderr.
func (s *passwordSession) Write(data []byte) (int, error) {
	if output := s.handshake(data); len(output) > 0 {
		if _, err := s.stderr.Write(output); err != nil {
			return 0, err //nolint:wrapcheck // transparent pass-through to the caller's writer
		}
	}
	return len(data), nil
}

// handshake returns the part of data that comes from the command itself.
func (s *passwordSession) handshake(data []byte) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ready {
		return data
	}
	s.pending = append(s.pending, data...)
	if _, output, found := bytes.Cut(s.pending, []byte(s.starter.ready+"\n")); found {
		s.ready = true
		s.pending = nil
		go s.feed()
		return output
	}
	s.answerPrompt()
	return nil
}

// answerPrompt sends the password at the first prompt. A second one means it was
// wrong, and closing the input makes sudo give up instead of asking again.
func (s *passwordSession) answerPrompt() {
	prompts := bytes.Count(s.pending, []byte(s.starter.prompt))
	if prompts == s.prompts {
		return
	}
	s.prompts = prompts
	if prompts > 1 {
		s.rejected = true
		_ = s.pipeW.Close()
		return
	}
	// A failure means sudo is gone, which Wait reports.
	_, _ = io.WriteString(s.pipeW, s.starter.password+"\n")
}

// feed passes the caller's input to the command.
func (s *passwordSession) feed() {
	defer s.pipeW.Close()
	if s.stdin != nil {
		// Read keeps its own errors. What is left are write errors, and those
		// only mean that the command ended without reading all of its input.
		_, _ = io.Copy(s.pipeW, s)
	}
}

// Read reads the caller's input for as long as the command is running.
func (s *passwordSession) Read(p []byte) (int, error) {
	select {
	case <-s.done:
		return 0, io.EOF
	default:
	}
	n, err := s.stdin.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.mu.Lock()
		s.inputErr = err
		s.mu.Unlock()
	}
	return n, err //nolint:wrapcheck // transparent pass-through to the caller's reader
}

// Wait waits for the command to finish.
func (s *passwordSession) Wait() error {
	err := s.waiter.Wait()
	s.close()

	s.mu.Lock()
	rejected, inputErr := s.rejected, s.inputErr
	message := bytes.ReplaceAll(s.pending, []byte(s.starter.prompt), nil)
	s.pending = nil
	s.mu.Unlock()

	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err //nolint:wrapcheck // the command's own result
	case rejected:
		return ErrPasswordRejected
	case err == nil && inputErr != nil:
		// The command took the end of a truncated input for the real one.
		return fmt.Errorf("read command input: %w", inputErr)
	}
	if len(message) > 0 {
		// The command never ran, so what sudo said is the only explanation.
		_, _ = s.stderr.Write(message)
	}
	return err //nolint:wrapcheck // the command's own result
}

func (s *passwordSession) close() {
	s.closeOnce.Do(func() {
		close(s.done)
		_ = s.pipeR.Close()
		_ = s.pipeW.Close()
	})
}
