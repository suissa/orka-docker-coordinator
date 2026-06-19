/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sozercan/orka/internal/workerenv"
)

const (
	codeExecBackendDocker = "docker"

	codeExecDockerImageEnv       = workerenv.CodeExecDockerImage
	codeExecDockerPythonImageEnv = workerenv.CodeExecDockerPythonImage
	codeExecDockerNodeImageEnv   = workerenv.CodeExecDockerNodeImage
	codeExecDockerBashImageEnv   = workerenv.CodeExecDockerBashImage
	codeExecDockerCPUsEnv        = workerenv.CodeExecDockerCPUs
	codeExecDockerMemoryEnv      = workerenv.CodeExecDockerMemory
	codeExecDockerPidsLimitEnv   = workerenv.CodeExecDockerPidsLimit

	defaultCodeExecDockerPythonImage = "python:3.12-alpine"
	defaultCodeExecDockerNodeImage   = "node:22-alpine"
	defaultCodeExecDockerBashImage   = "bash:5.2-alpine"
	defaultCodeExecDockerCPUs        = "1"
	defaultCodeExecDockerMemory      = "512m"
	defaultCodeExecDockerPidsLimit   = "128"
	codeExecDockerCodeMountPath      = "/orka-code"
)

// DockerCodeExecutor runs code in a short-lived standalone Docker container.
//
// It intentionally uses plain `docker run --rm` and does not require Swarm,
// Compose, Kubernetes, or any cluster-level scheduler.
type DockerCodeExecutor struct{}

var _ SandboxClient = (*DockerCodeExecutor)(nil)

// Run executes a sandbox request with the Docker backend.
func (e *DockerCodeExecutor) Run(ctx context.Context, req SandboxRunRequest) SandboxRunResult {
	return sandboxRunResultFromCodeExecResult(e.Execute(ctx, codeExecutionRequestFromSandboxRunRequest(req)))
}

// Execute runs the request with a regular Docker container.
func (e *DockerCodeExecutor) Execute(ctx context.Context, req CodeExecutionRequest) CodeExecResult {
	start := time.Now()
	result := CodeExecResult{ExitCode: -1}

	if req.WorkDir == "" {
		req.WorkDir = "/tmp/orka-exec"
	}
	if req.OutputLimitBytes <= 0 {
		req.OutputLimitBytes = defaultCodeExecOutputLimitBytes
	}
	if req.Timeout <= 0 {
		req.Timeout = defaultCodeExecTimeout
	}
	if req.Backend == "" {
		req.Backend = codeExecBackendDocker
	}
	if err := populateCodeExecRequestResourceAudit(&req); err != nil {
		return CodeExecResult{Error: fmt.Sprintf("failed to configure code execution resources: %v", err), ExitCode: -1}
	}
	if err := os.MkdirAll(req.WorkDir, 0755); err != nil {
		return CodeExecResult{Error: fmt.Sprintf("failed to create work directory: %v", err), ExitCode: -1}
	}

	execCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	ctx = execCtx

	defer func() {
		auditCodeExec(ctx, req, result, time.Since(start))
	}()

	result = e.execute(ctx, req)
	return result
}

func (e *DockerCodeExecutor) execute(ctx context.Context, req CodeExecutionRequest) CodeExecResult {
	if req.Language == codeLanguageBash || req.Language == codeLanguageShell {
		if msg := checkDenyPatterns(req.Code, req.DenyPatterns); msg != "" {
			return CodeExecResult{Error: msg, ExitCode: -1}
		}
	}

	scriptName, containerCmd, err := codeExecDockerScript(req.Language)
	if err != nil {
		return CodeExecResult{Error: err.Error(), ExitCode: -1}
	}

	runDir, err := os.MkdirTemp(req.WorkDir, "docker-code-*")
	if err != nil {
		return CodeExecResult{Error: fmt.Sprintf("failed to create docker code directory: %v", err), ExitCode: -1}
	}
	defer os.RemoveAll(runDir) //nolint:errcheck

	mode := os.FileMode(0600)
	if req.Language == codeLanguageBash || req.Language == codeLanguageShell {
		mode = 0700
	}
	if err := os.WriteFile(filepath.Join(runDir, scriptName), []byte(req.Code), mode); err != nil {
		return CodeExecResult{Error: fmt.Sprintf("failed to write docker code file: %v", err), ExitCode: -1}
	}

	args := codeExecDockerRunArgs(req, runDir, containerCmd)
	cmd := exec.CommandContext(ctx, "docker", args...)
	return e.runCommand(ctx, cmd, req.OutputLimitBytes)
}

func codeExecDockerScript(language string) (string, []string, error) {
	switch language {
	case codeLanguagePython, python3BinaryName:
		return "code.py", []string{python3BinaryName, codeExecDockerCodeMountPath + "/code.py"}, nil
	case codeLanguageJavaScript, codeLanguageNode:
		return "code.js", []string{codeLanguageNode, codeExecDockerCodeMountPath + "/code.js"}, nil
	case codeLanguageBash:
		return "code.sh", []string{codeLanguageBash, codeExecDockerCodeMountPath + "/code.sh"}, nil
	case codeLanguageShell:
		return "code.sh", []string{"sh", codeExecDockerCodeMountPath + "/code.sh"}, nil
	default:
		return "", nil, fmt.Errorf("unsupported language: %s", language)
	}
}

func codeExecDockerRunArgs(req CodeExecutionRequest, hostCodeDir string, containerCmd []string) []string {
	provider := codeExecRequestProviderScope(req)
	image := codeExecDockerImageForScope(req.Language, provider, req.Tenant)
	args := []string{
		"run", "--rm",
		"--network", "none",
		"--read-only",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--cpus", codeExecScopedEnv(codeExecDockerCPUsEnv, provider, req.Tenant, defaultCodeExecDockerCPUs),
		"--memory", codeExecScopedEnv(codeExecDockerMemoryEnv, provider, req.Tenant, defaultCodeExecDockerMemory),
		"--pids-limit", codeExecScopedEnv(codeExecDockerPidsLimitEnv, provider, req.Tenant, defaultCodeExecDockerPidsLimit),
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=64m",
		"-v", hostCodeDir + ":" + codeExecDockerCodeMountPath + ":ro",
		"-w", codeExecDockerCodeMountPath,
		image,
	}
	return append(args, containerCmd...)
}

func codeExecDockerImageForScope(language, provider, tenant string) string {
	if image := codeExecScopedEnv(codeExecDockerImageEnv, provider, tenant, ""); image != "" {
		return image
	}
	switch language {
	case codeLanguagePython, python3BinaryName:
		return codeExecScopedEnv(codeExecDockerPythonImageEnv, provider, tenant, defaultCodeExecDockerPythonImage)
	case codeLanguageJavaScript, codeLanguageNode:
		return codeExecScopedEnv(codeExecDockerNodeImageEnv, provider, tenant, defaultCodeExecDockerNodeImage)
	case codeLanguageBash, codeLanguageShell:
		return codeExecScopedEnv(codeExecDockerBashImageEnv, provider, tenant, defaultCodeExecDockerBashImage)
	default:
		return codeExecScopedEnv(codeExecDockerImageEnv, provider, tenant, defaultCodeExecDockerBashImage)
	}
}

func codeExecDockerResourceAuditForRequest(req CodeExecutionRequest) map[string]string {
	return codeExecDockerResourceAuditForScope(codeExecRequestProviderScope(req), req.Tenant)
}

func codeExecDockerResourceAuditForScope(provider, tenant string) map[string]string {
	return map[string]string{
		"cpus":       codeExecScopedEnv(codeExecDockerCPUsEnv, provider, tenant, defaultCodeExecDockerCPUs),
		"memory":     codeExecScopedEnv(codeExecDockerMemoryEnv, provider, tenant, defaultCodeExecDockerMemory),
		"pids_limit": codeExecScopedEnv(codeExecDockerPidsLimitEnv, provider, tenant, defaultCodeExecDockerPidsLimit),
	}
}

func (e *DockerCodeExecutor) runCommand(ctx context.Context, cmd *exec.Cmd, outputLimitBytes int64) CodeExecResult {
	stdout := newCappedBuffer(outputLimitBytes)
	stderr := newCappedBuffer(outputLimitBytes)
	cmd.Stdout = &codeExecOutputWriter{ctx: ctx, dst: stdout}
	cmd.Stderr = &codeExecOutputWriter{ctx: ctx, dst: stderr}
	cmd.Stdin = bytes.NewReader(nil)
	cmd.Env = scrubCodeExecEnv(os.Environ())

	err := cmd.Run()

	result := CodeExecResult{
		Output:          stdout.String(),
		ExitCode:        0,
		OutputTruncated: stdout.Truncated(),
		ErrorTruncated:  stderr.Truncated(),
	}
	if stderr.Len() > 0 || stderr.Truncated() {
		result.Error = stderr.String()
	}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			result.TimedOut = true
			result.ExitCode = -1
			result.Error = appendCodeExecError(result.Error, "execution timed out")
		} else if exitErr, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exitErr.ExitCode()
		} else {
			result.ExitCode = -1
			if result.Error == "" {
				result.Error = err.Error()
			}
		}
	} else if ctx.Err() == context.DeadlineExceeded {
		result.TimedOut = true
		result.ExitCode = -1
		result.Error = appendCodeExecError(result.Error, "execution timed out")
	}
	result.Error = strings.TrimSuffix(result.Error, "\n")
	return result
}
