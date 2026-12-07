package validator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

type repairInput struct {
	Upgrade          upgradeContext  `json:"upgrade"`
	APIDifferences   []apiDifference `json:"api_differences,omitempty"`
	Files            []repairSource  `json:"files"`
	ProposalFeedback string          `json:"previous_proposal_feedback,omitempty"`
}

func repairProject(ctx context.Context, project mavenProject, base string, maxAttempts int, stdout, stderr io.Writer) (status int) {
	fail := func(err error) int {
		fmt.Fprintf(stderr, "ERROR %v\n", err)
		return exitSetupError
	}
	lock, err := lockCheckout(ctx, project.root)
	if err != nil {
		return fail(err)
	}
	defer lock.Close()
	artifacts, err := os.MkdirTemp("", commandName+"-repair-")
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "Repair artifacts in %s\n", artifacts)
	session := repairSession{project: project, files: make(map[string]appliedSource)}
	accepted := false
	defer func() {
		if accepted || len(session.files) == 0 {
			return
		}
		if err := session.restore(); err != nil {
			status = fail(fmt.Errorf("restore sources: %w (snapshots in %s)", err, artifacts))
		} else {
			fmt.Fprintln(stdout, "Restored pre-repair source files")
		}
	}()
	logPath := filepath.Join(artifacts, "initial-build.log")
	passed, err := recordBuild(ctx, project, logPath, stdout, stderr)
	if err != nil {
		return fail(err)
	}
	if passed {
		fmt.Fprintln(stdout, "PASS Maven clean test succeeded")
		return 0
	}

	analyzer := newAPIAnalyzer(project)
	var model modelConfig
	var feedback string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		sources, err := compilerSources(project, logPath)
		if err != nil {
			return fail(err)
		}
		if len(sources) == 0 {
			fmt.Fprintf(stderr, "FAIL Maven failed without Java compiler errors in checkout sources. See %s\n", logPath)
			return exitBuildFailed
		}
		if attempt == 1 {
			model, err = configuredModel()
			if err != nil {
				return fail(err)
			}
		}
		dir := filepath.Join(artifacts, fmt.Sprintf("attempt-%02d", attempt))
		if err := os.Mkdir(dir, 0700); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "Repair attempt %d/%d for %d Java file(s)\n", attempt, maxAttempts, len(sources))
		upgrade, err := inspectUpgrade(ctx, project, base, sources)
		if err != nil {
			return fail(err)
		}
		base = upgrade.Base
		api := analyzer.differences(ctx, upgrade.Dependencies, sources)
		response, err := model.request(ctx, repairInput{upgrade, api, sources, feedback}, dir)
		if err != nil {
			return fail(fmt.Errorf("request model proposal: %w", err))
		}
		edits, err := parseEdits(response)
		var changes []sourceChange
		if err == nil {
			changes, err = planEdits(sources, edits)
		}
		if err != nil {
			feedback = err.Error()
			fmt.Fprintf(stderr, "Repair proposal rejected: %s\n", feedback)
			continue
		}
		feedback = ""
		if err := session.apply(ctx, dir, changes); err != nil {
			return fail(err)
		}
		logPath = filepath.Join(dir, "build.log")
		passed, err := recordBuild(ctx, project, logPath, stdout, stderr)
		if err != nil {
			return fail(err)
		}
		if passed {
			if err := session.verify(); err != nil {
				return fail(err)
			}
			accepted = true
			fmt.Fprintf(stdout, "PASS Repair passed Maven clean test on attempt %d\n", attempt)
			return 0
		}
	}
	fmt.Fprintf(stderr, "FAIL No repair passed Maven clean test after %d proposal(s). See %s\n", maxAttempts, artifacts)
	return exitBuildFailed
}

func lockCheckout(ctx context.Context, root string) (*os.File, error) {
	output, err := gitCommand(ctx, root, "rev-parse", "--absolute-git-dir").Output()
	if err != nil {
		return nil, fmt.Errorf("locate Git metadata: %w", err)
	}
	// Share the checkout lock with older versions so only one repair can run at a time.
	path := filepath.Join(strings.TrimSuffix(string(output), "\n"), "ssc-validator.lock")
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("lock checkout for repair: %w", err)
	}
	return lock, nil
}

func recordBuild(ctx context.Context, project mavenProject, path string, stdout, stderr io.Writer) (bool, error) {
	log, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return false, err
	}
	buildErr := project.build(ctx, io.MultiWriter(stdout, log), io.MultiWriter(stderr, log))
	if err := errors.Join(log.Close(), ctx.Err()); err != nil {
		return false, err
	}
	var failure *exec.ExitError
	if errors.As(buildErr, &failure) && failure.ExitCode() >= 0 {
		return false, nil
	}
	return buildErr == nil, buildErr
}

type sourceChange struct {
	path   string
	before string
	after  string
}

func planEdits(sources []repairSource, edits []sourceEdit) ([]sourceChange, error) {
	byPath := make(map[string]sourceChange, len(sources))
	for _, source := range sources {
		byPath[source.Path] = sourceChange{source.Path, source.Content, source.Content}
	}
	for _, edit := range edits {
		change, ok := byPath[edit.Path]
		if !ok {
			return nil, fmt.Errorf("edit path %q is outside the reported Java files", edit.Path)
		}
		if edit.New == nil || edit.Old == "" || strings.Count(change.after, edit.Old) != 1 {
			return nil, fmt.Errorf("each edit for %s must include new text and exactly one matching old snippet", edit.Path)
		}
		change.after = strings.Replace(change.after, edit.Old, *edit.New, 1)
		byPath[edit.Path] = change
	}
	var changes []sourceChange
	for _, source := range sources {
		change := byPath[source.Path]
		if change.before != change.after {
			changes = append(changes, change)
		}
	}
	if len(changes) == 0 {
		return nil, errors.New("the proposed edits make no source changes")
	}
	return changes, nil
}

type appliedSource struct {
	original string
	current  string
}

type repairSession struct {
	project mavenProject
	files   map[string]appliedSource
}

func (s repairSession) apply(ctx context.Context, artifacts string, changes []sourceChange) error {
	if err := s.verify(); err != nil {
		return err
	}
	for _, change := range changes {
		if err := s.compare(change.path, change.before); err != nil {
			return err
		}
		for _, snapshot := range []struct{ name, content string }{{"before", change.before}, {"after", change.after}} {
			path := filepath.Join(artifacts, snapshot.name, filepath.FromSlash(change.path))
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte(snapshot.content), 0600); err != nil {
				return err
			}
		}
	}
	cmd := gitCommand(ctx, artifacts, "--no-pager", "diff", "--no-index", "--no-color", "--no-ext-diff", "--no-textconv", "--", "before", "after")
	diff, err := cmd.Output()
	var difference *exec.ExitError
	if err != nil && (!errors.As(err, &difference) || difference.ExitCode() != 1) {
		return err
	}
	if err := os.WriteFile(filepath.Join(artifacts, "changes.diff"), diff, 0600); err != nil {
		return err
	}
	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.replace(change.path, change.before, change.after); err != nil {
			return err
		}
		file, edited := s.files[change.path]
		if !edited {
			file.original = change.before
		}
		file.current = change.after
		s.files[change.path] = file
	}
	return nil
}

func (s repairSession) verify() error {
	for path, file := range s.files {
		if err := s.compare(path, file.current); err != nil {
			return err
		}
	}
	return nil
}

func (s repairSession) restore() error {
	var paths []string
	for path := range s.files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	var result error
	for _, path := range paths {
		file := s.files[path]
		if err := s.replace(path, file.current, file.original); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (s repairSession) compare(relative, expected string) error {
	path := filepath.Join(s.project.root, filepath.FromSlash(relative))
	if resolveJavaSource(s.project, path) != relative {
		return fmt.Errorf("source path %q no longer identifies the original checkout file", relative)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(content) != expected {
		return fmt.Errorf("source %s changed outside this repair", relative)
	}
	return nil
}

func (s repairSession) replace(relative, expected, updated string) error {
	if err := s.compare(relative, expected); err != nil {
		return err
	}
	path := filepath.Join(s.project.root, filepath.FromSlash(relative))
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), "."+commandName+"-repair-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := io.WriteString(temp, updated)
	if err := errors.Join(writeErr, temp.Chmod(info.Mode().Perm()), temp.Close()); err != nil {
		return err
	}
	if err := s.compare(relative, expected); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}
