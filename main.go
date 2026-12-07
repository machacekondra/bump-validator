package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	commandName     = "bump-validator"
	exitBuildFailed = 1
	exitSetupError  = 2
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	status := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(status)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(commandName, flag.ContinueOnError)
	flags.SetOutput(stderr)
	pomOverride := flags.String("pom", "", "Path to a Maven POM, relative to the current directory or absolute")
	repair := flags.Bool("repair", false, "Attempt to repair compilation errors with a model")
	base := flags.String("base", "", "Git revision before the POM upgrade (defaults to HEAD for local changes)")
	attempts := flags.Int("max-attempts", 3, "Maximum number of model proposals in repair mode")
	flags.Usage = func() {
		fmt.Fprintf(stderr, "Usage\n  %s [--pom path] [--repair [--base revision] [--max-attempts count]] [-- Maven options]\n", commandName)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitSetupError
	}
	if *repair && *attempts < 1 {
		fmt.Fprintln(stderr, "ERROR --max-attempts must be positive")
		return exitSetupError
	}

	dir, err := os.Getwd()
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		fmt.Fprintf(stderr, "ERROR locating the current directory: %v\n", err)
		return exitSetupError
	}
	root, err := gitRoot(ctx, dir)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR locating the Git checkout: %v\n", err)
		return exitSetupError
	}
	pom, err := selectPom(dir, root, *pomOverride)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR selecting the Maven project: %v\n", err)
		return exitSetupError
	}

	projectDir := filepath.Dir(pom)
	wrapper, err := findFile(projectDir, root, "mvnw")
	if err != nil {
		fmt.Fprintf(stderr, "ERROR locating the Maven wrapper: %v\n", err)
		return exitSetupError
	}
	project := mavenProject{root: root, pom: pom, wrapper: wrapper, options: flags.Args()}
	fmt.Fprintf(stdout, "Validating %s\n", pom)
	if *repair {
		return repairProject(ctx, project, *base, *attempts, stdout, stderr)
	}
	if err := project.build(ctx, stdout, stderr); err != nil {
		var failure *exec.ExitError
		if errors.As(err, &failure) {
			fmt.Fprintf(stderr, "FAIL Maven clean test failed (%s)\n", failure.ProcessState)
			return exitBuildFailed
		}
		fmt.Fprintf(stderr, "ERROR starting Maven: %v\n", err)
		return exitSetupError
	}
	fmt.Fprintln(stdout, "PASS Maven clean test succeeded")
	return 0
}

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

func gitRoot(ctx context.Context, dir string) (string, error) {
	cmd := gitCommand(ctx, dir, "rev-parse", "--show-toplevel")
	output, err := cmd.Output()
	if err != nil {
		var failure *exec.ExitError
		if errors.As(err, &failure) && len(failure.Stderr) > 0 {
			return "", fmt.Errorf("%s", strings.TrimSpace(string(failure.Stderr)))
		}
		return "", err
	}
	return filepath.EvalSymlinks(strings.TrimSuffix(string(output), "\n"))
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
