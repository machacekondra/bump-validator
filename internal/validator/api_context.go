package validator

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type apiDifference struct {
	Dependency string   `json:"dependency"`
	Class      string   `json:"class"`
	Removed    []string `json:"removed,omitempty"`
	Added      []string `json:"added,omitempty"`
}

type apiAnalyzer struct {
	project    mavenProject
	javap      string
	repository string
	jars       map[dependency]string
}

var (
	coordinatePart = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)
	javaImport     = regexp.MustCompile(`(?m)^\s*import\s+(static\s+)?([\w.$]+)(\.\*)?\s*;`)
	javaIdentifier = regexp.MustCompile(`[A-Za-z_$][\w$]*`)
)

func newAPIAnalyzer(project mavenProject) apiAnalyzer {
	javap, _ := exec.LookPath("javap")
	if javaHome := os.Getenv("JAVA_HOME"); javaHome != "" {
		if jdkTool, err := exec.LookPath(filepath.Join(javaHome, "bin", "javap")); err == nil {
			javap = jdkTool
		}
	}
	return apiAnalyzer{project, javap, mavenRepository(project), map[dependency]string{}}
}

func (a apiAnalyzer) differences(ctx context.Context, upgrades []dependencyChange, sources []repairSource) []apiDifference {
	if a.javap == "" || a.repository == "" {
		return nil
	}
	hints := classHints(sources)
	seen := make(map[[2]dependency]bool)
	var results []apiDifference
	for _, change := range upgrades {
		pair := [2]dependency{change.Before, change.After}
		if seen[pair] || ctx.Err() != nil {
			continue
		}
		seen[pair] = true
		oldJar, newJar := a.jar(ctx, change.Before), a.jar(ctx, change.After)
		if oldJar == "" || newJar == "" {
			continue
		}
		oldClasses, newClasses := jarClasses(oldJar), jarClasses(newJar)
		if oldClasses == nil || newClasses == nil {
			continue
		}
		classes := make(map[string]bool)
		for _, archive := range []map[string]bool{oldClasses, newClasses} {
			for class := range archive {
				if hints[class] || hints[strings.ReplaceAll(class, "$", ".")] || hints[simpleClassName(class)] {
					classes[class] = true
				}
			}
		}
		ordered := make([]string, 0, len(classes))
		for class := range classes {
			ordered = append(ordered, class)
		}
		slices.Sort(ordered)
		for _, class := range ordered {
			var old, updated []string
			if oldClasses[class] {
				old = a.signatures(ctx, oldJar, class)
				if old == nil {
					continue
				}
			}
			if newClasses[class] {
				updated = a.signatures(ctx, newJar, class)
				if updated == nil {
					continue
				}
			}
			removed, added := changedSignatures(old, updated), changedSignatures(updated, old)
			if len(removed)+len(added) != 0 {
				coordinate := change.After.Group + ":" + change.After.Artifact + " " + change.Before.Version + " -> " + change.After.Version
				results = append(results, apiDifference{coordinate, class, removed, added})
			}
		}
	}
	return results
}

func (a apiAnalyzer) jar(ctx context.Context, d dependency) string {
	if jar, known := a.jars[d]; known {
		return jar
	}
	a.jars[d] = ""
	if d.Type != "" && d.Type != "jar" && d.Type != "bundle" && d.Type != "test-jar" {
		return ""
	}
	groupParts := strings.Split(d.Group, ".")
	for _, field := range append(groupParts, d.Artifact, d.Version) {
		if !coordinatePart.MatchString(field) {
			return ""
		}
	}
	classifier := d.Classifier
	if d.Type == "test-jar" && classifier == "" {
		classifier = "tests"
	}
	filename := d.Artifact + "-" + d.Version
	arg := strings.Join([]string{d.Group, d.Artifact, d.Version, "jar"}, ":")
	if classifier != "" {
		if !coordinatePart.MatchString(classifier) {
			return ""
		}
		filename += "-" + classifier
		arg += ":" + classifier
	}
	path := filepath.Join(a.repository, filepath.Join(groupParts...), d.Artifact, d.Version, filename+".jar")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		fetch, cancel := context.WithTimeout(ctx, 45*time.Second)
		cmd := a.project.command(fetch, "-N", "dependency:get", "-Dartifact="+arg, "-Dtransitive=false")
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		_ = cmd.Run() // A missing artifact leaves compiler and POM context available.
		cancel()
	}
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		a.jars[d] = path
	}
	return a.jars[d]
}

func jarClasses(path string) map[string]bool {
	jar, err := zip.OpenReader(path)
	if err != nil {
		return nil
	}
	defer jar.Close()
	classes := make(map[string]bool)
	for _, entry := range jar.File {
		if strings.HasSuffix(entry.Name, ".class") && !strings.HasPrefix(entry.Name, "META-INF/") {
			classes[strings.ReplaceAll(strings.TrimSuffix(entry.Name, ".class"), "/", ".")] = true
		}
	}
	return classes
}

func classHints(sources []repairSource) map[string]bool {
	hints := make(map[string]bool)
	for _, source := range sources {
		for _, entry := range javaImport.FindAllStringSubmatch(source.Content, -1) {
			class := entry[2]
			if entry[1] != "" && entry[3] == "" {
				if dot := strings.LastIndex(class, "."); dot >= 0 {
					class = class[:dot]
				}
			}
			if entry[1] != "" || entry[3] == "" {
				hints[class], hints[simpleClassName(class)] = true, true
			}
		}
		lines := strings.Split(source.Content, "\n")
		for _, diagnostic := range source.Diagnostics {
			context := diagnostic.Message
			if diagnostic.Line > 0 && diagnostic.Line <= len(lines) {
				context += "\n" + lines[diagnostic.Line-1]
			}
			for _, name := range javaIdentifier.FindAllString(context, -1) {
				hints[name] = true
			}
		}
	}
	return hints
}

func simpleClassName(class string) string {
	return class[strings.LastIndexAny(class, ".$")+1:]
}

func (a apiAnalyzer) signatures(ctx context.Context, jar, class string) []string {
	cmd := exec.CommandContext(ctx, a.javap, "-protected", "-classpath", jar, class)
	cmd.Env = withoutModelKey(cmd.Environ())
	output, err := cmd.Output()
	if err != nil {
		return nil
	}
	signatures := []string{}
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && line != "}" && !strings.HasPrefix(line, "Compiled from ") {
			signatures = append(signatures, line)
		}
	}
	return signatures
}

func changedSignatures(from, to []string) []string {
	known := make(map[string]bool, len(to))
	for _, signature := range to {
		known[signature] = true
	}
	var changed []string
	for _, signature := range from {
		if !known[signature] {
			changed = append(changed, signature)
		}
	}
	return changed
}

func mavenRepository(project mavenProject) string {
	home, _ := os.UserHomeDir()
	settings := filepath.Join(home, ".m2", "settings.xml")
	repository := ""
	for i, arg := range project.options {
		if value, ok := strings.CutPrefix(arg, "-Dmaven.repo.local="); ok {
			repository = value
		}
		if value, ok := strings.CutPrefix(arg, "--settings="); ok {
			settings = value
		}
		if (arg == "-s" || arg == "--settings") && i+1 < len(project.options) {
			settings = project.options[i+1]
		}
	}
	projectDir := filepath.Dir(project.pom)
	if repository == "" {
		if !filepath.IsAbs(settings) {
			settings = filepath.Join(projectDir, settings)
		}
		if contents, err := os.ReadFile(settings); err == nil {
			var config struct {
				Repository string `xml:"localRepository"`
				// Credentials and repositories stay in Maven and are not model input.
			}
			if xml.Unmarshal(contents, &config) == nil {
				repository = strings.TrimSpace(strings.ReplaceAll(config.Repository, "${user.home}", home))
			}
		}
	}
	if repository == "" && home != "" {
		repository = filepath.Join(home, ".m2", "repository")
	}
	if repository != "" && !filepath.IsAbs(repository) {
		repository = filepath.Join(projectDir, repository)
	}
	return repository
}
