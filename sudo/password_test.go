package sudo_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/k0sproject/rig/v2/cmd"
	"github.com/k0sproject/rig/v2/protocol"
	"github.com/k0sproject/rig/v2/rigtest"
	"github.com/k0sproject/rig/v2/sudo"
	"github.com/stretchr/testify/require"
)

const testPassword = `s3cret pw'"$x`

var (
	promptRe = regexp.MustCompile(`\[sudo via rig, key=[0-9a-f]{32}\] password:`)
	readyRe  = regexp.MustCompile(`rig-sudo-ready-[0-9a-f]{32}`)
)

// fakePasswordSudo behaves like sudo -S: it asks for a password up to three times and
// then runs run, which gets whatever input is left.
func fakePasswordSudo(accept string, askPassword bool, run func(a *rigtest.A, stdin io.Reader) error) rigtest.CommandHandler {
	return func(a *rigtest.A) error {
		stdin := bufio.NewReader(a.Stdin)
		for attempt := 0; askPassword; attempt++ {
			if attempt == 3 {
				return errProbe
			}
			// Split, as it can be on a real connection.
			prompt := promptRe.FindString(a.Command)
			_, _ = io.WriteString(a.Stderr, prompt[:10])
			_, _ = io.WriteString(a.Stderr, prompt[10:])
			line, err := stdin.ReadString('\n')
			if err != nil {
				_, _ = io.WriteString(a.Stderr, "sudo: 1 incorrect password attempt\n")
				return errProbe
			}
			if line == accept+"\n" {
				break
			}
			_, _ = io.WriteString(a.Stderr, "Sorry, try again.\n")
		}
		_, _ = io.WriteString(a.Stderr, readyRe.FindString(a.Command)+"\n")
		if strings.Contains(a.Command, "id -u") {
			return nil
		}
		return run(a, stdin)
	}
}

func passwordRunner(handler rigtest.CommandHandler) *rigtest.MockRunner {
	mr := rigtest.NewMockRunner()
	mr.ErrDefault = errProbe
	mr.AddCommand(rigtest.HasPrefix("sudo -S -p "), handler)
	return mr
}

// abandoningRunner gives up on a command once its context is done, as the SSH
// protocol does on a connection that has gone silent.
type abandoningRunner struct{ *rigtest.MockRunner }

func (r abandoningRunner) StartProcess(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) (protocol.Waiter, error) {
	waiter, err := r.MockRunner.StartProcess(ctx, command, stdin, stdout, stderr)
	if err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- waiter.Wait() }()
	return abandoningWaiter{ctx: ctx, done: done}, nil
}

type abandoningWaiter struct {
	ctx  context.Context
	done chan error
}

func (w abandoningWaiter) Wait() error {
	select {
	case err := <-w.done:
		return err
	case <-w.ctx.Done():
		return w.ctx.Err()
	}
}

func echoInput(a *rigtest.A, stdin io.Reader) error {
	_, _ = fmt.Fprint(a.Stderr, "from command")
	_, err := io.Copy(a.Stdout, stdin)
	return err
}

func TestPasswordProvider(t *testing.T) {
	input := strings.Repeat("0123456789abcdef\n", 20000)

	for name, askPassword := range map[string]bool{"password required": true, "password not required": false} {
		t.Run(name, func(t *testing.T) {
			mr := passwordRunner(fakePasswordSudo(testPassword, askPassword, echoInput))
			runner, err := sudo.PasswordProvider(testPassword)(mr)
			require.NoError(t, err)

			var stderr strings.Builder
			out, err := runner.ExecOutput("cat", cmd.StdinString(input), cmd.Stderr(&stderr), cmd.TrimOutput(false))
			require.NoError(t, err)
			require.True(t, input == out, "input did not reach the command intact")
			require.Equal(t, "from command", stderr.String())

			for _, command := range mr.Commands() {
				require.NotContains(t, command, "s3cret")
			}
		})
	}

	t.Run("command without input gets end of file", func(t *testing.T) {
		mr := passwordRunner(fakePasswordSudo(testPassword, true, echoInput))
		runner, err := sudo.PasswordProvider(testPassword)(mr)
		require.NoError(t, err)
		out, err := runner.ExecOutput("cat")
		require.NoError(t, err)
		require.Empty(t, out)
	})

	t.Run("command that ignores its input", func(t *testing.T) {
		mr := passwordRunner(fakePasswordSudo(testPassword, true, func(*rigtest.A, io.Reader) error { return errProbe }))
		runner, err := sudo.PasswordProvider(testPassword)(mr)
		require.NoError(t, err)
		require.ErrorIs(t, runner.Exec("false", cmd.StdinString(input)), errProbe)
	})

	t.Run("input that fails to read is not a success", func(t *testing.T) {
		mr := passwordRunner(fakePasswordSudo(testPassword, true, echoInput))
		runner, err := sudo.PasswordProvider(testPassword)(mr)
		require.NoError(t, err)
		errRead := errors.New("disk read error")
		partial := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(errRead))
		require.ErrorIs(t, runner.Exec("cat", cmd.Stdin(partial)), errRead)
	})

	t.Run("wait can be repeated", func(t *testing.T) {
		mr := passwordRunner(fakePasswordSudo(testPassword, false, echoInput))
		runner, err := sudo.PasswordProvider(testPassword)(mr)
		require.NoError(t, err)
		waiter, err := runner.StartBackground("true")
		require.NoError(t, err)
		require.NoError(t, waiter.Wait())
		require.NotPanics(t, func() { _ = waiter.Wait() })
	})

	t.Run("blocked stderr does not outlive the context", func(t *testing.T) {
		mr := passwordRunner(fakePasswordSudo(testPassword, true, echoInput))
		runner, err := sudo.PasswordProvider(testPassword)(abandoningRunner{mr})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		stderrR, stderrW := io.Pipe() // never read
		t.Cleanup(func() { _ = stderrR.Close() })
		result := make(chan error, 1)
		go func() {
			waiter, err := runner.(protocol.ProcessStarter).StartProcess(ctx, "cat", nil, nil, stderrW)
			if err == nil {
				err = waiter.Wait()
			}
			result <- err
		}()
		select {
		case err := <-result:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(5 * time.Second):
			t.Fatal("Wait did not return after its context was done")
		}
	})

	t.Run("windows without administrator access", func(t *testing.T) {
		mr := rigtest.NewMockRunner()
		mr.Windows = true
		mr.ErrDefault = errProbe
		_, err := sudo.PasswordProvider(testPassword)(mr)
		require.ErrorIs(t, err, sudo.ErrNoSudo)
		require.NoError(t, mr.NotReceived(rigtest.Contains("sudo")))
	})

	t.Run("wrong password is sent once", func(t *testing.T) {
		mr := passwordRunner(fakePasswordSudo("other", true, echoInput))
		_, err := sudo.PasswordProvider(testPassword)(mr)
		require.ErrorIs(t, err, sudo.ErrPasswordRejected)
		require.NotContains(t, err.Error(), "s3cret")
		require.NoError(t, mr.NotReceived(rigtest.Contains("sudo -n")))
	})

	t.Run("reports why sudo failed", func(t *testing.T) {
		mr := passwordRunner(func(a *rigtest.A) error {
			_, _ = io.WriteString(a.Stderr, "deploy is not in the sudoers file\n")
			return errProbe
		})
		_, err := sudo.PasswordProvider(testPassword)(mr)
		require.ErrorIs(t, err, sudo.ErrNoSudo)
		require.ErrorContains(t, err, "not in the sudoers file")
	})

	t.Run("falls back to the default methods", func(t *testing.T) {
		mr := rigtest.NewMockRunner()
		mr.ErrDefault = errProbe
		mr.AddCommandSuccess(rigtest.HasPrefix("doas -n"))
		runner, err := sudo.PasswordProvider(testPassword)(mr)
		require.NoError(t, err)
		require.NoError(t, runner.Exec("whoami"))
		require.NoError(t, mr.Received(rigtest.Equal(sudo.Doas("whoami"))))
	})

	t.Run("root runs commands unmodified", func(t *testing.T) {
		mr := rootRunner()
		runner, err := sudo.PasswordProvider(testPassword)(mr)
		require.NoError(t, err)
		require.NoError(t, runner.Exec("whoami"))
		require.NoError(t, mr.Received(rigtest.Equal("whoami")))
		require.NoError(t, mr.NotReceived(rigtest.Contains("sudo")))
	})

	for _, password := range []string{"", "a\nb"} {
		t.Run(fmt.Sprintf("invalid password %q", password), func(t *testing.T) {
			mr := passwordRunner(fakePasswordSudo(password, true, echoInput))
			_, err := sudo.PasswordProvider(password)(mr)
			require.ErrorIs(t, err, sudo.ErrInvalidPassword)
			require.NoError(t, mr.NotReceived(rigtest.Contains("sudo")))
		})
	}
}
