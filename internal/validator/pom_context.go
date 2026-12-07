package validator

import (
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type dependency struct {
	Group      string `xml:"groupId" json:"group_id"`
	Artifact   string `xml:"artifactId" json:"artifact_id"`
	Version    string `xml:"version" json:"version"`
	Type       string `xml:"type" json:"type,omitempty"`
	Classifier string `xml:"classifier" json:"classifier,omitempty"`
}

type dependencyChange struct {
	POM    string     `json:"pom"`
	Before dependency `json:"before"`
	After  dependency `json:"after"`
}

type upgradeContext struct {
	Base         string             `json:"git_base,omitempty"`
	POMDiff      string             `json:"pom_diff,omitempty"`
	Dependencies []dependencyChange `json:"dependency_upgrades,omitempty"`
}

type mavenProperty struct {
	XMLName xml.Name
	Value   string `xml:",chardata"`
}

type dependencyDeclarations struct {
	Properties   mavenProperties `xml:"properties"`
	Dependencies []dependency    `xml:"dependencies>dependency"`
	Managed      []dependency    `xml:"dependencyManagement>dependencies>dependency"`
}

type pomModel struct {
	Group    string `xml:"groupId"`
	Artifact string `xml:"artifactId"`
	Version  string `xml:"version"`
	Parent   struct {
		dependency
		RelativePath *string `xml:"relativePath"`
	} `xml:"parent"`
	dependencyDeclarations
	Profiles []struct {
		ID string `xml:"id"`
		dependencyDeclarations
	} `xml:"profiles>profile"`
}

// Maven property elements have arbitrary names. Unmarshal them as children of properties.
type mavenProperties struct {
	Values []mavenProperty `xml:",any"`
}

type resolvedPOM struct {
	properties   map[string]string
	managed      map[string]dependency
	declarations map[string]dependency
}

var propertyReference = regexp.MustCompile(`\$\{([^}]+)\}`)

func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = withoutModelKey(cmd.Environ())
	return cmd
}

func inspectUpgrade(ctx context.Context, project mavenProject, base string, sources []repairSource) (upgradeContext, error) {
	selectedPOM, err := filepath.Rel(project.root, project.pom)
	if err != nil {
		return upgradeContext{}, err
	}
	pathSpecs := []string{"--", ":(glob)**/pom.xml", ":(literal)" + filepath.ToSlash(selectedPOM)}
	diff := func(revision string, options ...string) ([]byte, error) {
		args := append([]string{"--no-pager", "diff", "--no-color", "--no-ext-diff", "--no-textconv"}, options...)
		return gitCommand(ctx, project.root, append(append(args, revision), pathSpecs...)...).Output()
	}
	revision := base
	if revision == "" {
		revision = "HEAD"
	}
	resolve := func(revision string) (string, error) {
		result, err := gitCommand(ctx, project.root, "rev-parse", "--verify", "--end-of-options", revision+"^{commit}").Output()
		return strings.TrimSpace(string(result)), err
	}
	commit, err := resolve(revision)
	if err != nil {
		if base == "" && ctx.Err() == nil {
			return upgradeContext{}, nil // An unborn HEAD has no earlier POM to compare against.
		}
		return upgradeContext{}, fmt.Errorf("resolve base revision %q: %w", revision, err)
	}
	names, err := diff(commit, "--name-only", "--no-renames", "-z")
	if err != nil {
		return upgradeContext{}, err
	}
	if base == "" && len(names) == 0 {
		if parent, err := resolve("HEAD^"); err == nil {
			commit = parent
			names, err = diff(commit, "--name-only", "--no-renames", "-z")
			if err != nil {
				return upgradeContext{}, err
			}
		}
	}
	patch, err := diff(commit, "--no-renames")
	if err != nil {
		return upgradeContext{}, err
	}
	result := upgradeContext{Base: commit, POMDiff: string(patch)}
	paths := strings.Split(strings.TrimSuffix(string(names), "\x00"), "\x00")
	paths = append(paths, filepath.ToSlash(selectedPOM))
	for _, source := range sources {
		module := filepath.Dir(filepath.Join(project.root, filepath.FromSlash(source.Path)))
		if pom, err := findFile(module, project.root, "pom.xml"); err == nil && pom != "" {
			if relative, err := filepath.Rel(project.root, pom); err == nil {
				paths = append(paths, filepath.ToSlash(relative))
			}
		}
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	before := make(map[string]*resolvedPOM)
	after := make(map[string]*resolvedPOM)
	readBase := func(path string) ([]byte, error) {
		return gitCommand(ctx, project.root, "show", commit+":"+filepath.ToSlash(path)).Output()
	}
	readWorking := func(path string) ([]byte, error) {
		absolute := filepath.Join(project.root, path)
		resolved, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			return nil, err
		}
		if _, ok := checkoutRelative(project.root, resolved); !ok {
			return nil, fmt.Errorf("POM %q is outside the Git checkout", path)
		}
		return os.ReadFile(resolved)
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		old := resolvePOM(path, readBase, before)
		current := resolvePOM(path, readWorking, after)
		if old == nil || current == nil {
			continue
		}
		var keys []string
		for key := range old.declarations {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		seen := make(map[dependencyChange]bool)
		for _, key := range keys {
			previous, updated := old.declarations[key], current.declarations[key]
			if previous.Version == "" || updated.Version == "" || previous.Version == updated.Version {
				continue
			}
			change := dependencyChange{POM: path, Before: previous, After: updated}
			if !seen[change] {
				result.Dependencies = append(result.Dependencies, change)
				seen[change] = true
			}
		}
	}
	return result, nil
}

func resolvePOM(path string, read func(string) ([]byte, error), cache map[string]*resolvedPOM) *resolvedPOM {
	path = filepath.Clean(path)
	if filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, ".."+string(filepath.Separator)) {
		return nil
	}
	if cached, ok := cache[path]; ok {
		return cached
	}
	cache[path] = nil // Also breaks cycles in malformed parent chains.
	contents, err := read(path)
	if err != nil {
		return nil
	}
	var pom pomModel
	if err := xml.Unmarshal(contents, &pom); err != nil {
		return nil
	}
	result := &resolvedPOM{map[string]string{}, map[string]dependency{}, map[string]dependency{}}
	parentPath := "../pom.xml"
	if pom.Parent.RelativePath != nil {
		parentPath = strings.TrimSpace(*pom.Parent.RelativePath)
	}
	if pom.Parent.Artifact != "" && parentPath != "" {
		parentFile := filepath.Join(filepath.Dir(path), parentPath)
		parent := resolvePOM(parentFile, read, cache)
		if parent == nil && !strings.HasSuffix(parentFile, ".xml") {
			parent = resolvePOM(filepath.Join(parentFile, "pom.xml"), read, cache)
		}
		if parent != nil {
			maps.Copy(result.properties, parent.properties)
			maps.Copy(result.managed, parent.managed)
		}
	}
	group, version := pom.Group, pom.Version
	if group == "" {
		group = pom.Parent.Group
	}
	if version == "" {
		version = pom.Parent.Version
	}
	for _, prefix := range []string{"project.", "pom."} {
		result.properties[prefix+"groupId"] = group
		result.properties[prefix+"artifactId"] = pom.Artifact
		result.properties[prefix+"version"] = version
		result.properties[prefix+"parent.version"] = pom.Parent.Version
	}
	addDeclarations(result, "", pom.dependencyDeclarations)
	if pom.Parent.Artifact != "" {
		parent := expandDependency(pom.Parent.dependency, result.properties)
		parent.Type = "pom"
		result.declarations["parent:"+dependencyKey(parent)] = parent
	}
	for _, profile := range pom.Profiles {
		context := &resolvedPOM{maps.Clone(result.properties), maps.Clone(result.managed), result.declarations}
		addDeclarations(context, "profile:"+profile.ID+":", profile.dependencyDeclarations)
	}
	cache[path] = result
	return result
}

func addDeclarations(pom *resolvedPOM, scope string, declarations dependencyDeclarations) {
	for _, property := range declarations.Properties.Values {
		pom.properties[property.XMLName.Local] = strings.TrimSpace(property.Value)
	}
	for _, managed := range declarations.Managed {
		managed = expandDependency(managed, pom.properties)
		key := dependencyKey(managed)
		pom.managed[key] = managed
		pom.declarations[scope+"managed:"+key] = managed
	}
	for _, item := range declarations.Dependencies {
		item = expandDependency(item, pom.properties)
		key := dependencyKey(item)
		if item.Version == "" {
			item.Version = pom.managed[key].Version
		}
		pom.declarations[scope+"dependency:"+key] = item
	}
}

func expandDependency(d dependency, properties map[string]string) dependency {
	for _, field := range []*string{&d.Group, &d.Artifact, &d.Version, &d.Type, &d.Classifier} {
		*field = strings.TrimSpace(*field)
		for range 12 {
			expanded := propertyReference.ReplaceAllStringFunc(*field, func(reference string) string {
				if value, ok := properties[reference[2:len(reference)-1]]; ok {
					return value
				}
				return reference
			})
			if expanded == *field {
				break
			}
			*field = expanded
		}
	}
	return d
}

func dependencyKey(d dependency) string {
	typ := d.Type
	if typ == "" {
		typ = "jar"
	}
	return strings.Join([]string{d.Group, d.Artifact, typ, d.Classifier}, ":")
}
