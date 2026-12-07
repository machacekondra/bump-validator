package validator

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	commandName     = "bump-validator"
	exitBuildFailed = 1
	exitSetupError  = 2
)

// Run executes the validator command and returns its exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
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
