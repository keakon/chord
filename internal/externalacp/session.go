package externalacp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	acp "github.com/coder/acp-go-sdk"

	"github.com/keakon/chord/internal/externalsupervisor"
)

// Config describes one ACP stdio worker process.
type Config struct {
	Command string
	// Args are supported launch options; Start prepends "acp --stdio".
	Args []string
	// Env is the complete environment passed to the worker process.
	Env        []string
	Dir        string
	RunID      string
	ReceiptDir string
	OnStderr   func(string)
	Client     acp.Client
}

// Session is one supervised ACP stdio process and its client-side connection.
type Session struct {
	supervisor *externalsupervisor.Supervisor
	connection *acp.ClientSideConnection
	groupGone  func() bool
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	stderr     io.ReadCloser

	processDone chan struct{}
	stderrDone  chan struct{}
	done        chan struct{}

	mu           sync.Mutex
	processErr   error
	shutdownOnce sync.Once
	shutdownErr  error
}

const (
	maxStderrLineBytes      = 1 << 20
	stderrLineTruncatedText = " [truncated]"
)

// Start launches one worker with the ACP stdio transport and binds its ACP
// client-side connection.
func Start(cfg Config) (*Session, error) {
	if cfg.Client == nil {
		return nil, errors.New("ACP client is required")
	}
	args, err := BuildArgs(cfg.Args)
	if err != nil {
		return nil, err
	}
	supervisor, err := externalsupervisor.Start(externalsupervisor.Config{
		Child: externalsupervisor.ChildSpec{
			Command: cfg.Command,
			Args:    args,
			Env:     cfg.Env,
			Dir:     cfg.Dir,
		},
		RunID:      cfg.RunID,
		ReceiptDir: cfg.ReceiptDir,
	})
	if err != nil {
		return nil, fmt.Errorf("start external ACP process: %w", err)
	}

	session := &Session{
		supervisor:  supervisor,
		groupGone:   supervisor.GroupGone,
		stdin:       supervisor.Stdin(),
		stdout:      supervisor.Stdout(),
		stderr:      supervisor.Stderr(),
		processDone: make(chan struct{}),
		stderrDone:  make(chan struct{}),
		done:        make(chan struct{}),
	}
	session.connection = acp.NewClientSideConnection(cfg.Client, session.stdin, session.stdout)
	go session.drainStderr(cfg.OnStderr)
	go session.waitForProcess()
	go func() {
		<-session.connection.Done()
		_ = session.Stop()
	}()
	return session, nil
}

// Initialize forwards initialize to the managed ACP agent.
func (s *Session) Initialize(ctx context.Context, request acp.InitializeRequest) (acp.InitializeResponse, error) {
	response, err := s.connection.Initialize(ctx, request)
	return response, s.stopIfContextEnded(ctx, err)
}

// Authenticate forwards authenticate to the managed ACP agent.
func (s *Session) Authenticate(ctx context.Context, request acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	response, err := s.connection.Authenticate(ctx, request)
	return response, s.stopIfContextEnded(ctx, err)
}

// NewSession forwards session/new to the managed ACP agent.
func (s *Session) NewSession(ctx context.Context, request acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	response, err := s.connection.NewSession(ctx, request)
	return response, s.stopIfContextEnded(ctx, err)
}

// ResumeSession forwards session/resume to the managed ACP agent.
func (s *Session) ResumeSession(ctx context.Context, request acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	response, err := s.connection.ResumeSession(ctx, request)
	return response, s.stopIfContextEnded(ctx, err)
}

// LoadSession forwards session/load to the managed ACP agent.
func (s *Session) LoadSession(ctx context.Context, request acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	response, err := s.connection.LoadSession(ctx, request)
	return response, s.stopIfContextEnded(ctx, err)
}

// Prompt forwards session/prompt to the managed ACP agent.
func (s *Session) Prompt(ctx context.Context, request acp.PromptRequest) (acp.PromptResponse, error) {
	response, err := s.connection.Prompt(ctx, request)
	return response, s.stopIfContextEnded(ctx, err)
}

// Cancel forwards session/cancel and then ends the supervised worker process.
func (s *Session) Cancel(ctx context.Context, notification acp.CancelNotification) error {
	err := s.connection.Cancel(ctx, notification)
	return errors.Join(err, s.Stop())
}

// CloseSession forwards session/close to the managed ACP agent.
func (s *Session) CloseSession(ctx context.Context, request acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	response, err := s.connection.CloseSession(ctx, request)
	return response, s.stopIfContextEnded(ctx, err)
}

// Done closes after the process and the adapter's pipe readers have stopped.
func (s *Session) Done() <-chan struct{} { return s.done }

// Stop requests graceful process termination, waits for the supervisor, and
// closes the adapter's pipe ends.
func (s *Session) Stop() error {
	s.shutdownOnce.Do(func() {
		s.shutdownErr = s.stop()
	})
	return s.shutdownErr
}

// Wait blocks until the managed process ends and its cleanup completes.
func (s *Session) Wait() error {
	<-s.processDone
	s.mu.Lock()
	processErr := s.processErr
	s.mu.Unlock()
	return errors.Join(processErr, s.Stop())
}

// ProcessEnded reports whether the managed process group is confirmed gone.
func (s *Session) ProcessEnded() bool { return s.TerminationProven() }

// TerminationProven reports whether the managed process group is confirmed
// gone.
func (s *Session) TerminationProven() bool { return s.groupGone() }

// ForceCleanup terminates the managed process group before waiting for normal
// supervisor cleanup.
func (s *Session) ForceCleanup() error {
	var forceErr error
	if !s.TerminationProven() {
		proven, err := s.supervisor.KillGroup()
		if err != nil {
			forceErr = fmt.Errorf("force cleanup external ACP process: %w", err)
		} else if !proven {
			forceErr = errors.New("external ACP process termination is not proven")
		}
	}
	stopErr := s.Stop()
	if s.TerminationProven() {
		forceErr = nil
	}
	return errors.Join(forceErr, stopErr)
}

func (s *Session) stop() error {
	stopErr := s.supervisor.Stop(0)
	_ = s.stdin.Close()
	_ = s.stdout.Close()
	_ = s.stderr.Close()
	<-s.processDone
	<-s.stderrDone

	if !s.TerminationProven() {
		proven, err := s.supervisor.KillGroup()
		if err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf("force cleanup external ACP process: %w", err))
		} else if !proven {
			stopErr = errors.Join(stopErr, errors.New("external ACP process termination is not proven"))
		}
	}
	close(s.done)
	return stopErr
}

func (s *Session) waitForProcess() {
	err := s.supervisor.Wait()
	s.mu.Lock()
	s.processErr = err
	s.mu.Unlock()
	close(s.processDone)
	_ = s.Stop()
}

func (s *Session) drainStderr(callback func(string)) {
	defer close(s.stderrDone)
	reader := bufio.NewReaderSize(s.stderr, 4096)
	line := make([]byte, 0, 16<<10)
	truncated := false
	for {
		part, prefix, err := reader.ReadLine()
		if len(part) > 0 && !truncated {
			remaining := maxStderrLineBytes - len(line)
			if len(part) > remaining {
				line = append(line, part[:remaining]...)
				truncated = true
			} else {
				line = append(line, part...)
			}
		}
		if !prefix {
			if truncated {
				line = line[:maxStderrLineBytes-len(stderrLineTruncatedText)]
				line = append(line, stderrLineTruncatedText...)
			}
			if callback != nil && (err == nil || len(line) > 0) {
				callback(string(line))
			}
			line = line[:0]
			truncated = false
		}
		if err != nil {
			return
		}
	}
}

func (s *Session) stopIfContextEnded(ctx context.Context, err error) error {
	if ctx == nil || ctx.Err() == nil {
		return err
	}
	return errors.Join(err, ctx.Err(), s.Stop())
}
