package validator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

type mavenProject struct {
	root    string
	pom     string
	wrapper string
	options []string
}

func (p mavenProject) command(ctx context.Context, goals ...string) *exec.Cmd {
	args := append([]string{"-B", "-f", filepath.Base(p.pom)}, goals...)
	args = append(args, p.options...)
	program := "mvn"
	if p.wrapper != "" {
		// The wrapper is a POSIX shell script, including in clones that lack its execute bit.
		program = "sh"
		args = append([]string{p.wrapper}, args...)
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = filepath.Dir(p.pom)
	cmd.Env = withoutModelKey(cmd.Environ())
	// Stop the wrapper and its Maven/JVM children before repairing or restoring files.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd
}

func (p mavenProject) build(ctx context.Context, stdout, stderr io.Writer) error {
	// Compile from scratch because incremental Maven builds can reuse classes from before the bump.
	cmd := p.command(ctx, "clean", "test")
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

func selectPom(dir, root, override string) (string, error) {
	if override != "" {
		if !filepath.IsAbs(override) {
			override = filepath.Join(dir, override)
		}
		pom, err := filepath.EvalSymlinks(override)
		if err != nil {
			return "", err
		}
		if _, ok := checkoutRelative(root, pom); !ok {
			return "", fmt.Errorf("POM %q is outside the Git checkout", pom)
		}
		info, err := os.Stat(pom)
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("POM %q is a non-regular file", pom)
		}
		return pom, nil
	}

	// Prefer the Git root POM so a multi-module build runs the entire Maven reactor.
	pom, err := findFile(root, root, "pom.xml")
	if err != nil || pom != "" {
		return pom, err
	}
	pom, err = findFile(dir, root, "pom.xml")
	if err != nil || pom != "" {
		return pom, err
	}
	return "", errors.New("no pom.xml found between the current directory and the Git root; specify --pom")
}

func findFile(dir, root, name string) (string, error) {
	for {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() {
			return path, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if dir == root || parent == dir {
			return "", nil
		}
		dir = parent
	}
}
