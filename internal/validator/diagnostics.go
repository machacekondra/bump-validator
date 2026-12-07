package validator

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	ansiSequence  = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	javaLocation  = regexp.MustCompile(`^(.+\.java):\[(\d+)(?:,(\d+))?\]\s*(.*)$`)
	javacLocation = regexp.MustCompile(`^(.+\.java):(\d+):\s*(?:error:\s*)?(.*)$`)
)

type compilerError struct {
	Line    int    `json:"line"`
	Column  int    `json:"column,omitempty"`
	Message string `json:"message"`
}

type repairSource struct {
	Path        string          `json:"path"`
	Content     string          `json:"source"`
	Diagnostics []compilerError `json:"compiler_errors"`
}

func compilerSources(project mavenProject, logPath string) ([]repairSource, error) {
	log, err := os.Open(logPath)
	if err != nil {
		return nil, err
	}
	defer log.Close()

	byPath := make(map[string][]compilerError)
	var path string
	var diagnostic compilerError
	flush := func() {
		if path == "" {
			return
		}
		for i, previous := range byPath[path] {
			if previous.Line != diagnostic.Line || previous.Column != diagnostic.Column {
				continue
			}
			if previous.Message == diagnostic.Message || strings.HasPrefix(previous.Message, diagnostic.Message+"\n") {
				return
			}
			if strings.HasPrefix(diagnostic.Message, previous.Message+"\n") {
				byPath[path][i] = diagnostic
				return
			}
		}
		byPath[path] = append(byPath[path], diagnostic)
	}

	scanner := bufio.NewScanner(log)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(ansiSequence.ReplaceAllString(scanner.Text(), ""))
		line, isError := strings.CutPrefix(line, "[ERROR]")
		line = strings.TrimSpace(line)
		if isError && (strings.HasPrefix(line, "symbol:") || strings.HasPrefix(line, "location:") ||
			strings.HasPrefix(line, "required:") || strings.HasPrefix(line, "found:") || strings.HasPrefix(line, "reason:")) {
			diagnostic.Message += "\n" + line
			continue
		}
		flush()
		path = ""
		if !isError {
			continue
		}
		match := javaLocation.FindStringSubmatch(line)
		if match != nil {
			diagnostic.Line, _ = strconv.Atoi(match[2])
			diagnostic.Column, _ = strconv.Atoi(match[3])
			diagnostic.Message = match[4]
		} else if match = javacLocation.FindStringSubmatch(line); match != nil {
			diagnostic.Line, _ = strconv.Atoi(match[2])
			diagnostic.Column = 0
			diagnostic.Message = match[3]
		}
		if match != nil {
			path = resolveJavaSource(project, match[1])
		}
	}
	flush()
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	paths := make([]string, 0, len(byPath))
	for path := range byPath {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var sources []repairSource
	for _, path := range paths {
		content, err := os.ReadFile(filepath.Join(project.root, filepath.FromSlash(path)))
		if err != nil {
			return nil, err
		}
		sources = append(sources, repairSource{Path: path, Content: string(content), Diagnostics: byPath[path]})
	}
	return sources, nil
}

func resolveJavaSource(project mavenProject, name string) string {
	name = strings.Trim(name, `"`)
	paths := []string{name}
	if !filepath.IsAbs(name) {
		paths = []string{filepath.Join(filepath.Dir(project.pom), name), filepath.Join(project.root, name)}
	}
	for _, path := range paths {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || filepath.Ext(resolved) != ".java" {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		rel, ok := checkoutRelative(project.root, resolved)
		if !ok {
			continue
		}
		if strings.Contains("/"+rel+"/", "/target/") || strings.Contains("/"+rel+"/", "/.git/") {
			continue
		}
		return rel
	}
	return ""
}

func checkoutRelative(root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}
