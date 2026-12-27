package runc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// RuncClient runc CLI 관리 인터페이스
type RuncClient interface {
	Create(ctx context.Context, id, bundleDir, pidFile string, ioOpts *IOOption) error
	// Start / Kill / Delete / State : 대상 컨테이너가 없으면 ErrNotFound를, ctx 취소/만료로 중단되면 ctx.Err()를 감싼 에러를 반환한다
	Start(ctx context.Context, id string) error
	Kill(ctx context.Context, id, signal string) error
	Delete(ctx context.Context, id string, force bool) error
	State(ctx context.Context, id string) (*RuncState, error)
	Run(ctx context.Context, id, bundleDir, pidFile string, ioOpts *IOOption) error
	// NewConsole : terminal 모드 컨테이너의 PTY master를 받을 Console 생성 (경로는 IOOption.ConsoleSocket으로 전달)
	NewConsole() (Console, error)
}

type runcClient struct {
	binaryPath string
}

// NewRuncClient RuncClient 인스턴스 생성 함수 (파라미터 : runc 바이너리 경로)
func NewRuncClient(binaryPath string) RuncClient {
	if binaryPath == "" {
		binaryPath = "runc"
	}
	return &runcClient{binaryPath: binaryPath}
}

// command : 실행할 runc 명령을 준비한다. gocker와 다른 프로세스 그룹에 둔다.
//
// Ctrl+C나 터미널 창이 닫힐 때의 신호는 터미널의 프로세스 그룹 전체에 전달된다. 같은 그룹에 두면 gocker가 정리하려고 실행한
// `runc delete`까지 죽어 컨테이너가 남는다. runc를 언제 중단할지는 gocker가 ctx로 정한다.
func (r *runcClient) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.binaryPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// Create : `runc create --bundle <bundleDir> [--pid-file <pidFile>] [--console-socket <sock>] <id>` 명령어 실행
func (r *runcClient) Create(ctx context.Context, id, bundleDir, pidFile string, ioOpts *IOOption) error {
	runcLogPath := filepath.Join(bundleDir, "runc.log")
	if ioOpts != nil && ioOpts.RuncLogPath != "" {
		runcLogPath = ioOpts.RuncLogPath
	}

	// runc 글로벌 옵션: runc --log <runcLogPath> create ...
	args := []string{"--log", runcLogPath, "create", "--bundle", bundleDir}
	if pidFile != "" {
		args = append(args, "--pid-file", pidFile)
	}
	if ioOpts != nil && ioOpts.ConsoleSocket != "" {
		args = append(args, "--console-socket", ioOpts.ConsoleSocket)
	}
	args = append(args, id)

	cmd := r.command(ctx, args...)

	if ioOpts != nil {
		if ioOpts.Stdin != nil {
			cmd.Stdin = ioOpts.Stdin
		}
		if ioOpts.Stdout != nil {
			cmd.Stdout = ioOpts.Stdout
		}
		if ioOpts.Stderr != nil {
			// *os.File을 직접 연결하여 익명 파이프 생성 및 runc init FD 상속 데드락을 원천 방지
			cmd.Stderr = ioOpts.Stderr
		}
	}

	if err := cmd.Run(); err != nil {
		// runc create 실패 시 runc 자체 진단 로그 파일(--log)을 읽어 에러에 포함
		if logData, readErr := os.ReadFile(runcLogPath); readErr == nil && len(logData) > 0 {
			return fmt.Errorf("runc create failed (%w): %s", err, strings.TrimSpace(string(logData)))
		}
		return fmt.Errorf("runc create failed: %w", err)
	}
	return nil
}

// Start : `runc start <id>` 명령어 실행
func (r *runcClient) Start(ctx context.Context, id string) error {
	cmd := r.command(ctx, "start", id)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return commandError(ctx, "start", err, stderr.String())
	}
	return nil
}

// Kill : `runc kill <id> <signal>` 실행
func (r *runcClient) Kill(ctx context.Context, id, signal string) error {
	if signal == "" {
		signal = "SIGTERM"
	}
	cmd := r.command(ctx, "kill", id, signal)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return commandError(ctx, "kill", err, stderr.String())
	}
	return nil
}

// Delete : `runc delete [--force] <id>` 명령어 실행
func (r *runcClient) Delete(ctx context.Context, id string, force bool) error {
	args := []string{"delete"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, id)

	cmd := r.command(ctx, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return commandError(ctx, "delete", err, stderr.String())
	}
	return nil
}

// State : `runc state <id>` 명령어 실행
func (r *runcClient) State(ctx context.Context, id string) (*RuncState, error) {
	cmd := r.command(ctx, "state", id)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, commandError(ctx, "state", err, stderr.String())
	}

	var state RuncState
	if err := json.Unmarshal(stdout.Bytes(), &state); err != nil {
		return nil, fmt.Errorf("parse runc state JSON: %w", err)
	}

	return &state, nil
}

// Run : `runc run --bundle <bundleDir> [--pid-file <pidFile>] [--console-socket <sock>] <id>` 명령어 실행
func (r *runcClient) Run(ctx context.Context, id, bundleDir, pidFile string, ioOpts *IOOption) error {
	runcLogPath := filepath.Join(bundleDir, "runc.log")
	if ioOpts != nil && ioOpts.RuncLogPath != "" {
		runcLogPath = ioOpts.RuncLogPath
	}

	args := []string{"--log", runcLogPath, "run", "--bundle", bundleDir}
	if pidFile != "" {
		args = append(args, "--pid-file", pidFile)
	}
	if ioOpts != nil && ioOpts.ConsoleSocket != "" {
		args = append(args, "--console-socket", ioOpts.ConsoleSocket)
	}
	args = append(args, id)

	cmd := r.command(ctx, args...)

	if ioOpts != nil {
		cmd.Stdin = ioOpts.Stdin
		cmd.Stdout = ioOpts.Stdout
		cmd.Stderr = ioOpts.Stderr
	}

	if err := cmd.Run(); err != nil {
		if logData, readErr := os.ReadFile(runcLogPath); readErr == nil && len(logData) > 0 {
			return fmt.Errorf("runc run failed (%w): %s", err, strings.TrimSpace(string(logData)))
		}
		return fmt.Errorf("runc run failed: %w", err)
	}
	return nil
}
