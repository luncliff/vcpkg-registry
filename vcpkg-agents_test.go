package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	copilot "github.com/microsoft/copilot-sdk/go/v2"
)

func TestParseOptionsDefaultModelAndScopes(t *testing.T) {
	options, err := ParseOptions([]string{
		"--prompt", "Dry run zlib-ng"})
	if err != nil {
		t.Fatal(err)
	}

	if options.Model != "gpt-6-luna" {
		t.Fatalf("model = %q, want gpt-6-luna", options.Model)
	}
	_, err = ParseOptions([]string{"--prompt", "x", "--write", "unknown"})
	if err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("unknown write scope error = %v", err)
	}
	if _, err = ParseOptions([]string{"--prompt", "x", "--sandbox"}); err == nil {
		t.Fatal("unused sandbox option remains accepted")
	}
}

func TestExplicitReadOnlyScopes(t *testing.T) {
	options, err := ParseOptions([]string{"--prompt", "inspect zlib", "--write", "none"})
	if err != nil {
		t.Fatal(err)
	}
	if scopes := resolvedWriteScopes(options.Write, "registry"); len(scopes) != 0 {
		t.Fatalf("read-only request grants writes: %v", scopes)
	}
	if _, err := ParseOptions([]string{"--prompt", "x", "--write", "none,ports"}); err == nil {
		t.Fatal("conflicting scopes accepted")
	}
}

func TestManifestRootsAndOverlayPrecedence(t *testing.T) {
	root := t.TempDir()
	explicit := filepath.Join(root, "explicit")
	configured := filepath.Join(root, "configured")
	mustMkdir(t, explicit)
	mustMkdir(t, configured)
	writeFile(t, filepath.Join(root, "vcpkg.json"), `{"dependencies":[]}`)
	writeFile(t, filepath.Join(root, "vcpkg-configuration.json"), `{"overlay-ports":["configured"]}`)
	t.Setenv("VCPKG_OVERLAY_PORTS", "")
	withWorkingDirectory(t, root, func() {
		config, err := NewRuntimeConfigBuilder(Options{ManifestRoot: root, OverlayPorts: []string{explicit}, LogRoot: t.TempDir()}).Build()
		if err != nil {
			t.Fatal(err)
		}
		if !samePath(config.Roots.Installed, filepath.Join(root, "vcpkg_installed")) ||
			len(config.OverlayPorts) != 2 || !samePath(config.OverlayPorts[0], explicit) || !samePath(config.OverlayPorts[1], configured) {
			t.Fatalf("manifest configuration = %+v", config)
		}
		_, err = NewRuntimeConfigBuilder(Options{OverlayPorts: []string{filepath.Join(root, "missing")}, LogRoot: t.TempDir()}).Build()
		if err == nil {
			t.Fatal("missing explicit overlay was silently discarded")
		}
	})
	registry := createRegistryFixture(t, "agent-precedence", successfulPortfile())
	_, ports, _ := resolveScenario("", registry, []string{explicit}, nil)
	if !samePath(ports[0], explicit) {
		t.Fatalf("explicit overlay lost precedence: %v", ports)
	}
}

func TestInitialDirtyPathsPreserveNames(t *testing.T) {
	root := t.TempDir()
	initGitRepository(t, root)
	path := filepath.Join(root, "a file.txt")
	writeFile(t, path, "first")
	runGitForTest(t, root, "add", ".")
	runGitForTest(t, root, "commit", "-m", "fixture")
	writeFile(t, path, "changed")
	dirty, err := gitDirtyPaths(root, "git")
	if err != nil || !containsPath(dirty, path) {
		t.Fatalf("dirty paths = %v, %v", dirty, err)
	}
	runGitForTest(t, root, "mv", "a file.txt", "renamed file.txt")
	dirty, err = gitDirtyPaths(root, "git")
	if err != nil || !containsPath(dirty, path) || !containsPath(dirty, filepath.Join(root, "renamed file.txt")) {
		t.Fatalf("rename paths = %v, %v", dirty, err)
	}
}

func TestStructuredResponseRejectsUnknownRoute(t *testing.T) {
	for _, response := range []string{`{}`, `{"route":{"other":{"goal":"x"}}}`, `{"route":{"planner":{},"port-editor":{}}}`, `{"route":{"planner":null}}`} {
		if _, err := decodeStructuredResponse(response, "planner"); err == nil {
			t.Fatalf("accepted invalid route: %s", response)
		}
	}
	if _, err := decodeStructuredResponse(`{"route":{"planner":{"goal":"x"}}}`, "planner", "port-editor"); err != nil {
		t.Fatal(err)
	}
}

func TestStructuredResponseRequiresSingleDestination(t *testing.T) {
	schema, err := NewPortInstaller(&RuntimeConfig{}).responseSchema()
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	var parsed jsonschema.Schema
	if err := json.Unmarshal(encoded, &parsed); err != nil {
		t.Fatal(err)
	}
	resolved, err := parsed.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	handoff := map[string]any{
		"goal": "Install minja", "evidence": []any{"port does not exist"},
		"ports": []any{"minja"}, "triplet": "x64-windows", "mode": "install", "requests": []any{},
	}
	for _, invalid := range []map[string]any{
		{"planner": handoff, "port-doctor": handoff},
		{"planner": nil, "port-doctor": nil},
	} {
		if err := resolved.Validate(map[string]any{"route": invalid}); err == nil {
			t.Errorf("schema permits an ambiguous or empty handoff: %v", invalid)
		}
	}
	if err := resolved.Validate(map[string]any{"route": map[string]any{"port-doctor": handoff}}); err != nil {
		t.Fatalf("single destination rejected: %v", err)
	}
}
func TestRequestedArgumentsRejectExtraPackages(t *testing.T) {
	requests := []InstallRequest{{Spec: "zlib", Triplet: "x64-windows"}, {Spec: "fmt[header-only]", Triplet: "x64-windows"}}
	for _, test := range []struct {
		args   []string
		remove bool
		valid  bool
	}{
		{[]string{"zlib", "fmt[header-only]", "--triplet", "x64-windows"}, false, true},
		{[]string{"zlib:x64-windows", "fmt[header-only]:x64-windows"}, false, true},
		{[]string{"zlib", "unrequested", "--triplet=x64-windows"}, false, false},
		{[]string{"zlib:x64-windows", "zlib:arm64-windows"}, false, false},
		{[]string{"fmt", "--triplet=x64-windows"}, false, false},
		{[]string{"fmt", "--triplet=x64-windows"}, true, true},
		{[]string{"fmt", "--triplet=x64-windows", "--recurse"}, true, false},
		{[]string{"unrequested", "--triplet=x64-windows"}, true, false},
	} {
		if err := validateRequestedArguments(test.args, requests, test.remove); (err == nil) != test.valid {
			t.Errorf("args %v, remove %v: %v", test.args, test.remove, err)
		}
	}
}

func TestRuntimeConfigBuilderDetectsRegistryAndManifest(t *testing.T) {
	t.Run("registry", func(t *testing.T) {
		root := createRegistryFixture(t, "agent-config-ok", successfulPortfile())
		initGitRepository(t, root)
		logRoot := t.TempDir()
		withWorkingDirectory(t, root, func() {
			options, err := ParseOptions([]string{"--prompt", "Dry run agent-config-ok", "--log-dir", logRoot, "--overlay-ports", filepath.Join(root, "ports"), "--x-buildtrees-root", filepath.Join(root, "buildtrees"), "--x-packages-root", filepath.Join(root, "packages"), "--x-install-root", filepath.Join(root, "installed")})
			if err != nil {
				t.Fatal(err)
			}
			config, err := NewRuntimeConfigBuilder(options).Build()
			if err != nil {
				t.Fatal(err)
			}
			if config.Scenario != "registry" {
				t.Fatalf("scenario = %q", config.Scenario)
			}
			if !samePath(config.WorkingDirectory, root) || !samePath(config.Workspace, root) || !samePath(sessionOptions(config, options, nil).WorkingDirectory, root) {
				t.Fatalf("invocation workspace = %q, %q", config.WorkingDirectory, config.Workspace)
			}
			if !containsPath(config.OverlayPorts, filepath.Join(root, "ports")) {
				t.Fatalf("registry ports overlay missing: %v", config.OverlayPorts)
			}
			if !insideAny(config.LogDirectory, []string{logRoot}) || !containsPath(configReadRoots(config), config.LogDirectory) {
				t.Fatalf("retained log directory outside configured roots: %s", config.LogDirectory)
			}
			logFile := filepath.Join(config.LogDirectory, "command-test.log")
			writeFile(t, logFile, "command output")
			if !fileExists(logFile) {
				t.Fatal("command log was not retained")
			}
		})
	})
	t.Run("manifest", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "vcpkg.json"), `{"dependencies":["zlib"]}`)
		withWorkingDirectory(t, root, func() {
			options, err := ParseOptions([]string{"--prompt", "Dry run", "--x-manifest-root", root})
			if err != nil {
				t.Fatal(err)
			}
			config, err := NewRuntimeConfigBuilder(options).Build()
			if err != nil {
				t.Fatal(err)
			}
			if config.Scenario != "manifest" || !samePath(config.ManifestRoot, root) {
				t.Fatalf("manifest detection = %q, %q", config.Scenario, config.ManifestRoot)
			}
		})
	})
	t.Run("empty default triplet", func(t *testing.T) {
		t.Setenv("VCPKG_DEFAULT_TRIPLET", "")
		root := createRegistryFixture(t, "agent-config-ok", successfulPortfile())
		withWorkingDirectory(t, root, func() {
			options, err := ParseOptions([]string{"--prompt", "dry run install agent-config-ok"})
			if err != nil {
				t.Fatal(err)
			}
			config, err := NewRuntimeConfigBuilder(options).Build()
			if err != nil {
				t.Fatal(err)
			}
			blockers := strings.Join(config.Blockers, "\n")
			if !strings.Contains(blockers, "VCPKG_DEFAULT_TRIPLET is set but empty") {
				t.Fatalf("default triplet blockers = %q", blockers)
			}
		})
	})
	t.Run("registry version preconditions", func(t *testing.T) {
		root := createRegistryFixture(t, "agent-crlf", successfulPortfile())
		initGitRepository(t, root)
		runGitForTest(t, root, "config", "core.autocrlf", "true")
		manifest := filepath.Join(root, "ports", "agent-crlf", "vcpkg.json")
		writeFile(t, manifest, strings.ReplaceAll(readFile(t, manifest), "\n", "\r\n"))
		withWorkingDirectory(t, root, func() {
			options, err := ParseOptions([]string{"--prompt", "Update agent-crlf"})
			if err != nil {
				t.Fatal(err)
			}
			config, err := NewRuntimeConfigBuilder(options).Build()
			if err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(config.Blockers, "\n")
			if !strings.Contains(joined, "core.autocrlf") || !strings.Contains(joined, "CRLF") {
				t.Fatalf("version precondition blockers = %v", config.Blockers)
			}
		})
	})
}
func TestResolveVcpkgRootsUsesLocalPrecedence(t *testing.T) {
	t.Run("explicit options", func(t *testing.T) {
		wd := t.TempDir()
		toolRoot := t.TempDir()
		writeFile(t, filepath.Join(toolRoot, ".vcpkg-root"), "")
		vcpkgPath := filepath.Join(toolRoot, "vcpkg")
		root := filepath.Join(t.TempDir(), "root")
		buildtrees := filepath.Join(t.TempDir(), "buildtrees")
		downloads := filepath.Join(t.TempDir(), "downloads")
		installed := filepath.Join(t.TempDir(), "installed")
		packages := filepath.Join(t.TempDir(), "packages")
		environment := NewVcpkgEnvironment([]string{
			"VCPKG_ROOT=" + t.TempDir(),
			"VCPKG_DOWNLOADS=" + downloads,
		})

		roots := resolveVcpkgRoots(Options{
			VcpkgRoot:      root,
			BuildtreesRoot: buildtrees,
			InstallRoot:    installed,
			PackagesRoot:   packages,
		}, wd, vcpkgPath, environment)
		want := VcpkgRoots{Vcpkg: root, Buildtrees: buildtrees, Downloads: downloads, Installed: installed, Packages: packages}
		if roots != want {
			t.Fatalf("roots = %+v, want %+v", roots, want)
		}
	})
	t.Run("workspace marker", func(t *testing.T) {
		wd := t.TempDir()
		writeFile(t, filepath.Join(wd, ".vcpkg-root"), "")
		toolRoot := t.TempDir()
		writeFile(t, filepath.Join(toolRoot, ".vcpkg-root"), "")
		roots := resolveVcpkgRoots(Options{}, wd, filepath.Join(toolRoot, "vcpkg"), NewVcpkgEnvironment(nil))
		if !samePath(roots.Vcpkg, wd) {
			t.Fatalf("vcpkg root = %q, want workspace marker %q", roots.Vcpkg, wd)
		}
	})
	t.Run("executable marker before environment", func(t *testing.T) {
		toolRoot := t.TempDir()
		writeFile(t, filepath.Join(toolRoot, ".vcpkg-root"), "")
		environmentRoot := t.TempDir()
		environment := NewVcpkgEnvironment([]string{"VCPKG_ROOT=" + environmentRoot})
		roots := resolveVcpkgRoots(Options{}, t.TempDir(), filepath.Join(toolRoot, "vcpkg"), environment)
		if !samePath(roots.Vcpkg, toolRoot) {
			t.Fatalf("vcpkg root = %q, want executable marker %q", roots.Vcpkg, toolRoot)
		}
	})
	t.Run("environment before executable directory fallback", func(t *testing.T) {
		toolDirectory := t.TempDir()
		environmentRoot := t.TempDir()
		environment := NewVcpkgEnvironment([]string{"VCPKG_ROOT=" + environmentRoot})
		roots := resolveVcpkgRoots(Options{}, t.TempDir(), filepath.Join(toolDirectory, "vcpkg"), environment)
		if !samePath(roots.Vcpkg, environmentRoot) {
			t.Fatalf("vcpkg root = %q, want environment root %q", roots.Vcpkg, environmentRoot)
		}
	})
}
func TestVcpkgEnvironmentInspectionAndScrubbing(t *testing.T) {
	t.Setenv("VCPKG_DEFAULT_TRIPLET", "")
	t.Setenv("VCPKG_BINARY_SOURCES", "clear;files,/secret?sig=secret-value,rw")
	t.Setenv("GITHUB_TOKEN", "github-token-value")
	t.Setenv("VCPKG_FEATURE_FLAGS", "dependencygraph,registries")
	t.Setenv("VCPKG_KEEP_ENV_VARS", "GITHUB_TOKEN")
	vcpkgEnvironment := NewVcpkgEnvironment(os.Environ())
	variables, _, blockers := vcpkgEnvironment.Inspect()
	foundEmpty, foundSecretStructure := false, false
	for _, variable := range variables {
		switch variable.Name {
		case "VCPKG_DEFAULT_TRIPLET":
			foundEmpty = variable.Blocker && variable.SafeValue == ""
		case "VCPKG_BINARY_SOURCES":
			foundSecretStructure = variable.Secret && variable.SafeValue == ""
		}
	}
	if !foundEmpty || !foundSecretStructure {
		t.Fatalf("variable statuses incomplete: %+v", variables)
	}
	if len(blockers) == 0 {
		t.Fatal("empty VCPKG_DEFAULT_TRIPLET did not block")
	}
	env := vcpkgEnvironment.CommandEnvironment()
	joined := strings.Join(env, "\n")
	for _, pair := range env {
		if strings.HasPrefix(pair, "GITHUB_TOKEN=") || strings.HasPrefix(pair, "GH_TOKEN=") {
			t.Fatal("GitHub credential leaked into vcpkg environment")
		}
	}
	if !strings.Contains(joined, "VCPKG_BINARY_SOURCES=") {
		t.Fatal("vcpkg binary source was incorrectly removed")
	}
	if !strings.Contains(joined, "VCPKG_FEATURE_FLAGS=-dependencygraph,registries") && !strings.Contains(joined, "VCPKG_FEATURE_FLAGS=registries,-dependencygraph") {
		t.Fatalf("dependencygraph was not disabled: %s", joined)
	}
	redacted := redactText("on expression: files,/secret?sig=secret-value")
	if strings.Contains(redacted, "secret-value") {
		t.Fatal("known secret remained after redaction")
	}
}
func TestVcpkgEnvironmentUsesCapturedSnapshot(t *testing.T) {
	root := t.TempDir()
	overlay := filepath.Join(root, "ports")
	vcpkgEnvironment := NewVcpkgEnvironment([]string{
		"VCPKG_ROOT=" + root,
		"VCPKG_OVERLAY_PORTS=" + overlay,
		"VCPKG_DOWNLOADS=" + filepath.Join(root, "downloads"),
	})
	changedRoot := t.TempDir()
	t.Setenv("VCPKG_ROOT", changedRoot)
	t.Setenv("VCPKG_OVERLAY_PORTS", t.TempDir())
	t.Setenv("VCPKG_DOWNLOADS", t.TempDir())

	ports := vcpkgEnvironment.OverlayPorts()
	if !samePath(vcpkgEnvironment.Root(), root) || !samePath(vcpkgEnvironment.Downloads(), filepath.Join(root, "downloads")) || len(ports) != 1 || ports[0] != overlay {
		t.Fatal("environment inspection did not use the captured snapshot")
	}
	variables, _, _ := vcpkgEnvironment.Inspect()
	for _, variable := range variables {
		if variable.Name == "VCPKG_ROOT" && !samePath(variable.SafeValue, root) {
			t.Fatalf("inspected VCPKG_ROOT = %q, want %q", variable.SafeValue, root)
		}
	}
}
func TestVcpkgEnvironmentKeepsWindowsSystemVariables(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows environment names are case-insensitive")
	}
	want := []string{`Path=C:\tools`, `SystemRoot=C:\Windows`, `ComSpec=C:\Windows\System32\cmd.exe`, `ProgramData=C:\ProgramData`, `SystemDrive=C:`}
	if got := (VcpkgEnvironment{}).Scrub(append(slices.Clone(want), "Gh_Token=discard"), nil); !slices.Equal(got, want) {
		t.Fatalf("scrubbed environment = %v, want %v", got, want)
	}
}
func TestPathGuardRejectsSiblingAndSymlinkEscape(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	mustMkdir(t, root)
	if insideAny(filepath.Join(root, "..", "outside.txt"), []string{root}) {
		t.Fatal("sibling path escaped root")
	}
	link := filepath.Join(root, "escape")
	outside := filepath.Join(t.TempDir(), "outside")
	mustMkdir(t, outside)
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if insideAny(filepath.Join(link, "secret.txt"), []string{root}) {
		t.Fatal("symlink escape was allowed")
	}
	broken := filepath.Join(root, "broken")
	missingTarget := filepath.Join(t.TempDir(), "missing-target")
	if err := os.Symlink(missingTarget, broken); err != nil {
		t.Skipf("dangling symlink unavailable: %v", err)
	}
	if insideAny(filepath.Join(broken, "new.txt"), []string{root}) {
		t.Fatal("dangling symlink was allowed")
	}
}
func newTestRuntimeConfig(t *testing.T, scenario string) *RuntimeConfig {
	t.Helper()
	workspace := t.TempDir()
	scratch := filepath.Join(workspace, ".scratch")
	logs := filepath.Join(scratch, "logs")
	for _, path := range []string{filepath.Join(workspace, "ports"), filepath.Join(workspace, "triplets"), filepath.Join(workspace, "versions"), logs, filepath.Join(scratch, "buildtrees"), filepath.Join(scratch, "downloads"), filepath.Join(scratch, "installed"), filepath.Join(scratch, "packages")} {
		mustMkdir(t, path)
	}
	tools := make(map[string]string)
	for _, name := range []string{"vcpkg", "git", "gh", "cmake", "ninja", "pwsh", "powershell", "bash", "curl", "tar"} {
		if path, err := exec.LookPath(name); err == nil {
			tools[name], _ = filepath.Abs(path)
		}
	}
	if tools["vcpkg"] == "" {
		t.Skip("vcpkg not found")
	}
	environment := NewVcpkgEnvironment(os.Environ())
	roots := resolveVcpkgRoots(Options{}, workspace, tools["vcpkg"], environment)
	roots.Buildtrees = filepath.Join(scratch, "buildtrees")
	roots.Downloads = filepath.Join(scratch, "downloads")
	roots.Installed = filepath.Join(scratch, "installed")
	roots.Packages = filepath.Join(scratch, "packages")
	writeScopes := defaultWriteScopes(scenario)
	return &RuntimeConfig{WorkingDirectory: workspace, Workspace: workspace, Scenario: scenario, Tools: tools, Roots: roots, OverlayPorts: []string{filepath.Join(workspace, "ports")}, OverlayTriplets: []string{filepath.Join(workspace, "triplets")}, VcpkgEnv: environment, LogDirectory: logs, WriteScopes: writeScopes}
}
func createPortFixture(t *testing.T, portsRoot, name string) string {
	t.Helper()
	return createPortFixtureAt(t, portsRoot, name, successfulPortfile())
}
func createPortFixtureAt(t *testing.T, portsRoot, name, portfile string) string {
	t.Helper()
	root := filepath.Join(portsRoot, name)
	manifest := fmt.Sprintf(`{
  "name": %q,
  "version": "1.0.0",
  "description": "vcpkg agent team test fixture",
  "license": "MIT"
}`, name)
	writeFile(t, filepath.Join(root, "vcpkg.json"), manifest)
	writeFile(t, filepath.Join(root, "portfile.cmake"), portfile)
	return root
}
func initGitRepository(t *testing.T, root string) {
	t.Helper()
	runGitForTest(t, root, "init")
	runGitForTest(t, root, "config", "user.name", "vcpkg-agents-test")
	runGitForTest(t, root, "config", "user.email", "vcpkg-agents-test@localhost")
	runGitForTest(t, root, "config", "core.autocrlf", "false")
}
func runGitForTest(t *testing.T, root string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}
func createRegistryFixture(t *testing.T, portName, portfile string) string {
	t.Helper()
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, "versions"))
	writeFile(t, filepath.Join(root, "versions", "baseline.json"), "{\"default\":{}}\n")
	createPortFixtureAt(t, filepath.Join(root, "ports"), portName, portfile)
	return root
}

func successfulPortfile() string {
	return `file(MAKE_DIRECTORY "${CURRENT_PACKAGES_DIR}/share/${PORT}")
file(WRITE "${CURRENT_PACKAGES_DIR}/share/${PORT}/copyright" "MIT")
`
}

func withWorkingDirectory(t *testing.T, path string, action func()) {
	t.Helper()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(path); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(previous); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	}()
	action()
}

func testConfig(t *testing.T) *RuntimeConfig {
	t.Helper()
	root := t.TempDir()
	tools := make(map[string]string)
	for _, name := range []string{"vcpkg", "git", "cmake", "gh"} {
		if path, err := exec.LookPath(name); err == nil {
			tools[name] = path
		}
	}
	config := &RuntimeConfig{Workspace: root, WorkingDirectory: root, Scenario: "registry", Tools: tools, Roots: VcpkgRoots{Vcpkg: os.Getenv("VCPKG_ROOT"), Buildtrees: filepath.Join(root, "b"), Installed: filepath.Join(root, "i"), Packages: filepath.Join(root, "p")}, LogDirectory: filepath.Join(root, "logs"), OverlayPorts: []string{filepath.Join(root, "ports")}, OverlayTriplets: []string{filepath.Join(root, "triplets")}, WriteScopes: defaultWriteScopes("registry"), VcpkgEnv: NewVcpkgEnvironment(os.Environ())}
	for _, directory := range []string{config.LogDirectory, config.Roots.Buildtrees, config.Roots.Installed, config.Roots.Packages, config.OverlayPorts[0], config.OverlayTriplets[0]} {
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
	}
	return config
}

func TestAgentDefinitionsContainWorkToolsOnly(t *testing.T) {
	config := &RuntimeConfig{}
	agentDefinitions := []copilot.CustomAgentConfig{NewPlanner(config).definition(), NewEnvironmentDetector(config).definition(), NewPortInstaller(config).definition(), NewPortDoctor(config).definition(), NewPortEditor(config).definition(), NewTripletEditor(config).definition(), NewBaselineUpdater(config).definition()}
	for _, agent := range agentDefinitions {
		for _, tool := range agent.Tools {
			if strings.Contains(tool, "_to_") {
				t.Errorf("%s exposes routing tool %q", agent.Name, tool)
			}
		}
	}
}
func TestStructuredHandoffExcludesSession(t *testing.T) {
	encoded, err := json.Marshal(Handoff{Session: &copilot.Session{SessionID: "shared-session"}, Goal: "continue", Evidence: []string{"verified"}})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("shared-session")) {
		t.Fatalf("session leaked into structured result: %s", encoded)
	}
}

func assertResponseSchemaRoutes(t *testing.T, name string, schema map[string]any, err error, want ...string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range append([]string{`"additionalProperties":false`, `"route"`}, want...) {
		if expected != `"additionalProperties":false` && expected != `"route"` {
			expected = `"` + expected + `"`
		}
		if !bytes.Contains(encoded, []byte(expected)) {
			t.Fatalf("%s schema lacks %s: %s", name, expected, encoded)
		}
	}
	if bytes.Contains(encoded, []byte(`"Session"`)) || bytes.Contains(encoded, []byte(`"session"`)) {
		t.Fatalf("session leaked into response schema: %s", encoded)
	}
}

func TestAgentStructuredResponseSchemas(t *testing.T) {
	config := &RuntimeConfig{}
	planner := NewPlanner(config)
	schema, err := planner.responseSchema(false)
	assertResponseSchemaRoutes(t, planner.name, schema, err, "environment-detector", "port-installer", "baseline-updater", "user")
	initialSchema, err := planner.responseSchema(true)
	assertResponseSchemaRoutes(t, planner.name, initialSchema, err, "environment-detector")
	initialJSON, err := json.Marshal(initialSchema)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{`"port-installer"`, `"baseline-updater"`, `"user"`} {
		if bytes.Contains(initialJSON, []byte(forbidden)) {
			t.Fatalf("initial request can skip detection via %s", forbidden)
		}
	}
	detector := NewEnvironmentDetector(config)
	schema, err = detector.responseSchema()
	if err != nil || schema["type"] != "object" {
		t.Fatalf("%s direct reply schema = %v, %v", detector.name, schema, err)
	}
	installer := NewPortInstaller(config)
	schema, err = installer.responseSchema()
	assertResponseSchemaRoutes(t, installer.name, schema, err, "port-doctor", "planner")
	doctor := NewPortDoctor(config)
	schema, err = doctor.responseSchema()
	assertResponseSchemaRoutes(t, doctor.name, schema, err, "port-editor", "triplet-editor", "planner")
	editor := NewPortEditor(config)
	schema, err = editor.responseSchema()
	if err != nil || schema["type"] != "object" {
		t.Fatalf("%s direct handoff schema = %v, %v", editor.name, schema, err)
	}
	triplet := NewTripletEditor(config)
	schema, err = triplet.responseSchema()
	assertResponseSchemaRoutes(t, triplet.name, schema, err, "environment-detector", "planner")
	baseline := NewBaselineUpdater(config)
	schema, err = baseline.responseSchema()
	if err != nil || schema["type"] != "object" {
		t.Fatalf("%s direct handoff schema = %v, %v", baseline.name, schema, err)
	}
}

func TestCopilotClientOptionsUsesSystemRuntimeOrEmbeddedFallback(t *testing.T) {
	workspace := t.TempDir()
	embedded := copilotClientOptions(workspace, "")
	if embedded.Runtime != nil {
		t.Fatalf("embedded fallback unexpectedly selected runtime %T", embedded.Runtime)
	}

	systemPath := filepath.Join(workspace, "copilot")
	external := copilotClientOptions(workspace, systemPath)
	connection, ok := external.Runtime.(copilot.SpawnedStdioConnection)
	if !ok {
		t.Fatalf("system runtime connection = %T", external.Runtime)
	}
	if connection.Path != systemPath || connection.WorkingDirectory != workspace {
		t.Fatalf("system runtime connection = %+v", connection)
	}
}

func TestAgentChannelShutdown(t *testing.T) {
	config := &RuntimeConfig{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	userRequests := make(chan Handoff)
	detectRequests := make(chan Handoff)
	environmentReports := make(chan Handoff)
	installRequests := make(chan Handoff)
	installReports := make(chan Handoff)
	installFailures := make(chan Handoff)
	portGoals := make(chan Handoff)
	tripletGoals := make(chan Handoff)
	blockers := make(chan Handoff)
	retries := make(chan Handoff)
	reinstalls := make(chan Handoff)
	hostRequests := make(chan Handoff)
	hostFacts := make(chan Handoff)
	baselineRequests := make(chan Handoff)
	baselineReports := make(chan Handoff)
	final := make(chan FinalReport)
	errorsOut := make(chan error, 7)
	var wait sync.WaitGroup
	wait.Add(7)
	go NewPlanner(config).Run(ctx, userRequests, environmentReports, installReports, blockers, reinstalls, baselineReports,
		detectRequests, installRequests, baselineRequests, final, errorsOut, &wait)
	go NewEnvironmentDetector(config).Run(ctx, detectRequests, hostRequests, environmentReports, hostFacts, errorsOut, &wait)
	go NewPortInstaller(config).Run(ctx, installRequests, retries, installFailures, installReports, errorsOut, &wait)
	go NewPortDoctor(config).Run(ctx, installFailures, portGoals, tripletGoals, blockers, errorsOut, &wait)
	go NewPortEditor(config).Run(ctx, portGoals, retries, errorsOut, &wait)
	go NewTripletEditor(config).Run(ctx, tripletGoals, hostFacts, hostRequests, reinstalls, errorsOut, &wait)
	go NewBaselineUpdater(config).Run(ctx, baselineRequests, baselineReports, errorsOut, &wait)
	cancel()
	finished := make(chan struct{})
	go func() { wait.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("agents did not terminate after cancellation")
	}
	close(errorsOut)
	for err := range errorsOut {
		t.Errorf("unexpected error during shutdown: %v", err)
	}
}
func TestSessionPermissionPolicyUsesAgentTools(t *testing.T) {
	config := testConfig(t)
	planner, detector, installer := NewPlanner(config), NewEnvironmentDetector(config), NewPortInstaller(config)
	definitions := []copilot.CustomAgentConfig{planner.definition(), detector.definition(), installer.definition()}
	options := sessionOptions(config, Options{Model: defaultModel}, definitions)
	if options.Hooks.Handlers == nil || options.Hooks.Handlers.OnPostToolUse == nil || options.Hooks.Handlers.OnPreToolUse == nil {
		t.Fatal("session hooks must log tool calls and redact tool results")
	}
	wantNames := []string{"vcpkg_install", "vcpkg_remove", "vcpkg_list", "vcpkg_registry_version_update"}
	if len(options.Tools.Definitions) != len(wantNames) {
		t.Fatalf("tool definitions = %d, want %d", len(options.Tools.Definitions), len(wantNames))
	}
	for index, tool := range options.Tools.Definitions {
		if tool.Name != wantNames[index] || !tool.SkipPermission || tool.Exposure != copilot.ToolExposureExplicit {
			t.Errorf("tool definition = %+v", tool)
		}
		if strings.Contains(tool.Description, "registered CLI") || tool.Name != "vcpkg_registry_version_update" && !strings.Contains(tool.Description, "vcpkg help") {
			t.Errorf("%s description does not reflect CLI help: %q", tool.Name, tool.Description)
		}
		parameters, err := json.Marshal(tool.Parameters)
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{`"agent"`, `"tool"`, `"ports"`, `"triplet"`, `"directory"`} {
			if bytes.Contains(parameters, []byte(field)) {
				t.Errorf("%s exposes generic dispatch field %s: %s", tool.Name, field, parameters)
			}
		}
	}
	for _, name := range []string{"vcpkg_install", "vcpkg_remove", "vcpkg_list"} {
		if !slices.Contains(installer.tools, name) || slices.Contains(detector.tools, name) {
			t.Errorf("%s exposure does not match agent responsibility", name)
		}
	}
	if !slices.Contains(NewBaselineUpdater(config).tools, registryVersionTool.Name) {
		t.Fatal("baseline updater lacks the registry version tool")
	}
	manifestConfig := *config
	manifestConfig.Scenario = "manifest"
	if slices.Contains(NewPortInstaller(&manifestConfig).tools, "vcpkg_remove") {
		t.Fatal("manifest installer exposes vcpkg_remove")
	}
	if options.Permissions.Mode != "assisted" || options.Permissions.OnRequest != nil {
		t.Fatal("SDK assisted permission policy is not active")
	}
}

func TestBuiltInToolsAndToolUseGuard(t *testing.T) {
	config := testConfig(t)
	agents := []struct {
		name       string
		tools      []string
		powershell bool
	}{
		{"planner", NewPlanner(config).tools, false},
		{"environment-detector", NewEnvironmentDetector(config).tools, false},
		{"port-installer", NewPortInstaller(config).tools, false},
		{"port-doctor", NewPortDoctor(config).tools, false},
		{"port-editor", NewPortEditor(config).tools, false},
		{"triplet-editor", NewTripletEditor(config).tools, false},
		{"baseline-updater", NewBaselineUpdater(config).tools, false},
	}
	for _, agent := range agents {
		if !slices.Contains(agent.tools, "grep") || slices.Contains(agent.tools, "rg") {
			t.Errorf("%s search tools = %v", agent.name, agent.tools)
		}
		if slices.Contains(agent.tools, "powershell") != agent.powershell {
			t.Errorf("%s powershell exposure = %v", agent.name, agent.tools)
		}
	}

	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
	defer slog.SetDefault(previous)
	for _, test := range []struct {
		name    string
		tool    string
		command string
		denied  bool
	}{
		{"host status", "powershell", "gh auth status", false},
		{"enterprise host status", "powershell", "gh auth status --hostname github.example.com --active", false},
		{"show token", "powershell", "gh auth status --show-token", true},
		{"short show token", "powershell", "gh auth status -t", true},
		{"absolute gh token command", "powershell", `& 'C:\\Program Files\\GitHub CLI\\gh.exe' auth token`, true},
		{"bash token command", "bash", "gh auth token", true},
		{"unrelated short flag", "powershell", "git status -t", false},
		{"documentation text", "edit", "document gh auth status --show-token", false},
	} {
		result, err := guardToolUse(copilot.PreToolUseHookInput{ToolName: test.tool, ToolArgs: map[string]any{"command": test.command}}, copilot.HookInvocation{})
		if err != nil || (result != nil && result.PermissionDecision == "deny") != test.denied {
			t.Errorf("%s: result = %#v, error = %v", test.name, result, err)
		}
	}
	if !strings.Contains(output.String(), "name=powershell") || strings.Contains(output.String(), "show-token") || strings.Contains(output.String(), "auth token") {
		t.Fatalf("tool log contains arguments: %q", output.String())
	}
	if !strings.Contains(NewEnvironmentDetector(config).prompt, "gh auth status") {
		t.Fatal("GitHub host discovery is absent from environment verification")
	}
}

func TestPostToolHookRedactsResult(t *testing.T) {
	input := copilot.PostToolUseHookInput{
		ToolName:   "view",
		ToolResult: map[string]any{"content": "token=HOOK_PROBE_ONLY_FAKE_VALUE"},
	}
	output, err := (&RuntimeConfig{}).redactToolResult(input, copilot.HookInvocation{})
	if err != nil || output == nil {
		t.Fatalf("post-tool hook = %#v, %v", output, err)
	}
	redacted, ok := output.ModifiedResult.(map[string]any)
	content, contentOK := redacted["content"].(string)
	if !ok || !contentOK || strings.Contains(content, "HOOK_PROBE_ONLY_FAKE_VALUE") {
		t.Fatalf("post-tool result = %#v", output.ModifiedResult)
	}
}

func TestReadToolHookAllowsOnlyConfiguredRoots(t *testing.T) {
	workspace := t.TempDir()
	inside := filepath.Join(workspace, "ports")
	mustMkdir(t, inside)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	writeFile(t, outside, "outside")
	config := &RuntimeConfig{Workspace: workspace, WorkingDirectory: workspace}

	for _, test := range []struct {
		name  string
		tool  string
		args  any
		allow bool
	}{
		{"view inside", "view", map[string]any{"path": filepath.Join(inside, "vcpkg.json")}, true},
		{"view outside", "view", map[string]any{"path": outside}, false},
		{"glob wildcard inside", "glob", map[string]any{"paths": []string{workspace}, "pattern": "versions\\**\\*.json"}, true},
		{"glob escaping pattern", "glob", map[string]any{"paths": []string{workspace}, "pattern": "..\\**\\*"}, false},
		{"glob outside", "glob", map[string]any{"paths": []string{filepath.Dir(outside)}, "pattern": "*"}, false},
		{"grep default root", "grep", map[string]any{"pattern": "port"}, true},
		{"rg outside", "rg", map[string]any{"paths": []string{filepath.Dir(outside)}, "pattern": "port"}, false},
	} {
		output, err := config.guardToolUse(copilot.PreToolUseHookInput{ToolName: test.tool, ToolArgs: test.args, WorkingDirectory: workspace}, copilot.HookInvocation{})
		allowed := output != nil && output.PermissionDecision == "allow"
		if err != nil || allowed != test.allow {
			t.Errorf("%s: output = %#v, error = %v", test.name, output, err)
		}
	}
}

func TestReadToolHookAllowsCurrentSessionCheckpoint(t *testing.T) {
	workspace := t.TempDir()
	sessionID := "hook-session"
	config := &RuntimeConfig{Workspace: workspace, WorkingDirectory: workspace}
	checkpoint := filepath.Join(sessionStateReadRoot(sessionID), "checkpoints", "001-start.md")
	output, err := config.guardToolUse(copilot.PreToolUseHookInput{
		SessionID:        sessionID,
		ToolName:         "view",
		ToolArgs:         map[string]any{"path": checkpoint},
		WorkingDirectory: workspace,
	}, copilot.HookInvocation{})
	if err != nil || output == nil || output.PermissionDecision != "allow" {
		t.Fatalf("session checkpoint read = %#v, %v", output, err)
	}
}

func TestWriteToolHookAllowsOnlyAuthorizedScenarioRoots(t *testing.T) {
	workspace := t.TempDir()
	ports := filepath.Join(workspace, "ports")
	triplets := filepath.Join(workspace, "triplets")
	mustMkdir(t, ports)
	mustMkdir(t, triplets)
	config := &RuntimeConfig{
		Workspace:        workspace,
		WorkingDirectory: workspace,
		Scenario:         "registry",
		WriteScopes:      map[string]bool{"ports": true},
		OverlayTriplets:  []string{triplets},
	}

	inside := filepath.Join(ports, "agent-local-static", "vcpkg.json")
	outside := filepath.Join(triplets, "x64-windows.cmake")
	for _, test := range []struct {
		name  string
		path  string
		allow bool
	}{
		{"unbound port patch", inside, false},
		{"unauthorized triplet patch", outside, false},
	} {
		patch := "*** Begin Patch\n*** Add File: " + test.path + "\n+{}\n*** End Patch"
		output, err := config.guardToolUse(copilot.PreToolUseHookInput{ToolName: "apply_patch", ToolArgs: patch, WorkingDirectory: workspace}, copilot.HookInvocation{})
		allowed := output != nil && output.PermissionDecision == "allow"
		if err != nil || allowed != test.allow {
			t.Errorf("%s: output = %#v, error = %v", test.name, output, err)
		}
	}
}

func TestVerifyRegistryVersionMatchesCommittedPortTree(t *testing.T) {
	workspace := t.TempDir()
	port := "agent-version-check"
	portRoot := filepath.Join(workspace, "ports", port)
	mustMkdir(t, portRoot)
	writeFile(t, filepath.Join(portRoot, "vcpkg.json"), `{"name":"agent-version-check","version":"1.0.0"}`)
	initGitRepository(t, workspace)
	runGitForTest(t, workspace, "add", "ports")
	runGitForTest(t, workspace, "commit", "-m", "Add port")
	tree := strings.TrimSpace(runGitForTest(t, workspace, "rev-parse", "HEAD:ports/"+port))

	recordRoot := filepath.Join(workspace, "versions", "a-")
	mustMkdir(t, recordRoot)
	recordPath := filepath.Join(recordRoot, port+".json")
	writeFile(t, recordPath, fmt.Sprintf(`{"versions":[{"version":"1.0.0","port-version":0,"git-tree":%q}]}`, tree))
	writeFile(t, filepath.Join(workspace, "versions", "baseline.json"), fmt.Sprintf(`{"default":{%q:{"baseline":"1.0.0","port-version":0}}}`, port))
	config := &RuntimeConfig{Workspace: workspace, Tools: map[string]string{"git": "git"}}
	if err := verifyRegistryVersion(config, port, t.Context()); err != nil {
		t.Fatal(err)
	}

	writeFile(t, recordPath, `{"versions":[{"version":"1.0.0","port-version":0,"git-tree":"mismatch"}]}`)
	if err := verifyRegistryVersion(config, port, t.Context()); err == nil {
		t.Fatal("mismatched version git-tree was accepted")
	}
}

func TestTargetFileScope(t *testing.T) {
	config := newTestRuntimeConfig(t, "registry")
	message := Handoff{Ports: []string{"agent-one"}, Triplet: "x64-windows"}
	for _, relative := range []string{"vcpkg.json", filepath.Join("patches", "fix.patch")} {
		if _, err := targetFilePath(config, message, "port-editor", relative); err != nil {
			t.Fatal(err)
		}
	}
	for _, relative := range []string{"..\\agent-two\\vcpkg.json", "..\\..\\triplets\\x64-windows.cmake", filepath.Join(config.Workspace, "outside"), filepath.Join("agent-one", "portfile.cmake"), filepath.Join("ports", "agent-one", "vcpkg.json")} {
		if _, err := targetFilePath(config, message, "port-editor", relative); err == nil {
			t.Fatalf("escaped target accepted: %s", relative)
		}
	}
	if _, err := targetFilePath(config, message, "triplet-editor", "arm64-windows.cmake"); err == nil {
		t.Fatal("different triplet accepted")
	}
	target := filepath.Join(config.Workspace, "ports", "agent-one", "vcpkg.json")
	config.InitialDirty = []string{target}
	if _, err := targetFilePath(config, message, "port-editor", "vcpkg.json"); err == nil {
		t.Fatal("pre-existing target change accepted")
	}
}

func TestTargetFileDeletion(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "obsolete.patch")
	if err := applyTargetFile(path, targetFileArguments{Content: "obsolete patch"}); err != nil {
		t.Fatal(err)
	}
	if err := applyTargetFile(path, targetFileArguments{Delete: true, Content: "ambiguous"}); err == nil {
		t.Fatal("ambiguous deletion accepted")
	}
	if err := applyTargetFile(root, targetFileArguments{Delete: true}); err == nil {
		t.Fatal("directory deletion accepted")
	}
	if err := applyTargetFile(path, targetFileArguments{Delete: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target file not deleted: %v", err)
	}
	if err := applyTargetFile(path, targetFileArguments{Delete: true}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file deletion must report its error: %v", err)
	}
}

func TestCompletionRequiresActualMatchingInstall(t *testing.T) {
	request := InstallRequest{Spec: "agent-one[extra]", Triplet: "x64-windows"}
	message := Handoff{Mode: "install", Requests: []InstallRequest{request}}
	report := FinalReport{Status: "finished"}
	if err := verifyCompletion(report, message); err == nil {
		t.Fatal("model-only success accepted")
	}
	for _, args := range [][]string{
		{"agent-one", "--triplet=x64-windows"},
		{"agent-one[extra]", "--triplet=arm64-windows"},
		{"agent-one[extra]", "--triplet=x64-windows", "--dry-run"},
		{"agent-one[extra]", "--triplet=x64-windows", "--only-downloads"},
	} {
		message.commands = []commandRecord{{Command: "install", Args: args, Result: vcpkgCommandResult{ExitCode: 0}}}
		if err := verifyCompletion(report, message); err == nil {
			t.Fatalf("incomplete install accepted: %v", args)
		}
	}
	message.commands = []commandRecord{{Command: "install", Args: []string{"agent-one[extra]", "--triplet=x64-windows"}, Result: vcpkgCommandResult{ExitCode: 0}}}
	if err := verifyCompletion(report, message); err != nil {
		t.Fatal(err)
	}
	message.commands = append(message.commands, commandRecord{Command: "remove", Args: []string{"agent-one:x64-windows"}, Result: vcpkgCommandResult{ExitCode: 0}})
	if err := verifyCompletion(report, message); err == nil {
		t.Fatal("a removed package retained successful installation evidence")
	}
	message.commands = append(message.commands, message.commands[0])
	if err := verifyCompletion(report, message); err != nil {
		t.Fatalf("successful reinstall was not recognized: %v", err)
	}
	message.commands = append(message.commands, commandRecord{Command: "install", Args: message.commands[0].Args, Result: vcpkgCommandResult{ExitCode: 1}})
	if err := verifyCompletion(report, message); err == nil {
		t.Fatal("a failed retry retained successful installation evidence")
	}
}

func TestTripletChangeInvalidatesQualifiedInstalls(t *testing.T) {
	records := []commandRecord{
		{Command: "install", Args: []string{"zlib:x64-windows"}},
		{Command: "install", Args: []string{"fmt", "--triplet=x64-windows"}},
		{Command: "install", Args: []string{"zlib:arm64-windows"}},
	}
	remaining := discardTripletInstalls(records, "x64-windows")
	if len(remaining) != 1 || remaining[0].Args[0] != "zlib:arm64-windows" {
		t.Fatalf("stale installation evidence: %+v", remaining)
	}
}

func TestPortChangeInvalidatesBuildsAndPublication(t *testing.T) {
	message := Handoff{
		Mode: "install",
		Requests: []InstallRequest{
			{Spec: "consumer", Triplet: "x64-windows"},
			{Spec: "consumer", Triplet: "arm64-windows"},
		},
		commands: []commandRecord{
			{Command: "install", Args: []string{"consumer:x64-windows"}},
			{Command: "install", Args: []string{"consumer:arm64-windows"}},
		},
		publishedPorts: []string{"dependency", "unrelated"},
	}
	report := FinalReport{Status: "finished"}
	if err := verifyCompletion(report, message); err != nil {
		t.Fatal(err)
	}
	message.recordPortChange("dependency")
	if err := verifyCompletion(report, message); err == nil {
		t.Fatal("a changed dependency retained previous builds")
	}
	if len(message.commands) != 0 || !slices.Equal(message.publishedPorts, []string{"unrelated"}) {
		t.Fatalf("stale receipts after port edit: %+v", message)
	}
}

func TestGitHubReadsRejectMutation(t *testing.T) {
	for _, args := range [][]string{
		{"issue", "create", "--title", "unwanted"},
		{"api", "repos/example/project", "--method=DELETE"},
		{"api", "repos/example/project", "-f", "private=true"},
		{"auth", "status", "--show-token"},
	} {
		if err := validateGitHubRead(args); err == nil {
			t.Fatalf("unsafe GitHub operation accepted: %v", args)
		}
	}
	for _, args := range [][]string{{"auth", "status"}, {"search", "issues", "build error", "--repo", "microsoft/vcpkg"}, {"api", "repos/example/project/commits/main/check-runs"}} {
		if err := validateGitHubRead(args); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBaselineRejectsUnrelatedEntryChanges(t *testing.T) {
	before := []byte(`{"default":{"one":{"baseline":"1"},"two":{"baseline":"1"}}}`)
	if err := verifyBaselineChanges(before, []byte(`{"default":{"one":{"baseline":"2"},"two":{"baseline":"1"}}}`), "one"); err != nil {
		t.Fatal(err)
	}
	if err := verifyBaselineChanges(before, []byte(`{"default":{"one":{"baseline":"2"},"two":{"baseline":"2"}}}`), "one"); err == nil {
		t.Fatal("unrelated baseline change accepted")
	}
}
func TestVisualStudioProbeReadsInstallationState(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Visual Studio discovery is Windows-specific")
	}
	_, _, tools, err := discoverRuntimePaths()
	if err != nil {
		t.Fatal(err)
	}
	if tools["vswhere"] == "" {
		t.Skip("Visual Studio Installer is unavailable")
	}
	args, err := (probeArguments{Tool: "vswhere"}).validate()
	if err != nil {
		t.Fatal(err)
	}
	config := &RuntimeConfig{Tools: tools, Workspace: t.TempDir(), LogDirectory: t.TempDir(), VcpkgEnv: NewVcpkgEnvironment(os.Environ())}
	result, err := runReadCommand(t.Context(), config, "vswhere", args)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("Visual Studio probe = %+v, %v", result, err)
	}
	var installations []map[string]any
	if err := json.Unmarshal([]byte(readFile(t, result.Log)), &installations); err != nil {
		t.Fatal(err)
	}
	for _, installation := range installations {
		if _, ok := installation["isComplete"].(bool); !ok {
			t.Fatalf("probe omitted installation completeness: %v", installation)
		}
	}
}

func TestToolErrorsRemainVisibleFailures(t *testing.T) {
	tool := copilot.DefineTool("probe", "Probe a tool", func(params vcpkgArguments, invocation copilot.ToolInvocation) (vcpkgCommandResult, error) {
		return runReadCommand(t.Context(), &RuntimeConfig{Tools: map[string]string{}}, "git", params.Args)
	})
	result, err := visibleToolErrors(tool.Handler)(copilot.ToolInvocation{Arguments: map[string]any{"args": []any{"--version"}}})
	if err != nil || result.ResultType != "failure" || result.Error != "git is unavailable" || result.TextResultForLLM != result.Error {
		t.Fatalf("lost tool failure: %+v, %v", result, err)
	}
}

func TestRegistryPublicationVersionSchemes(t *testing.T) {
	for _, test := range []struct{ scheme, version string }{
		{"version", "1.2.3"}, {"version-string", "release-a"},
		{"version-semver", "1.2.3-beta.1"}, {"version-date", "2026-12-12"},
	} {
		t.Run(test.scheme, func(t *testing.T) {
			config := newTestRuntimeConfig(t, "registry")
			initGitRepository(t, config.Workspace)
			before := ""
			if test.scheme != "version-date" {
				writeFile(t, filepath.Join(config.Workspace, "versions", "baseline.json"), "{\"default\":{}}\n")
				runGitForTest(t, config.Workspace, "add", "versions")
				runGitForTest(t, config.Workspace, "commit", "-m", "Initial baseline")
				before = runGitForTest(t, config.Workspace, "rev-parse", "HEAD") + ".."
			}
			port := "agent-version"
			createPortFixture(t, filepath.Join(config.Workspace, "ports"), port)
			writeFile(t, filepath.Join(config.Workspace, "ports", port, "vcpkg.json"),
				fmt.Sprintf(`{"name":%q,%q:%q}`, port, test.scheme, test.version))
			unrelated := filepath.Join(config.Workspace, "versions", "u-", "unrelated.json")
			writeFile(t, unrelated, "unrelated user file\n")
			config.InitialDirty = []string{unrelated}
			result, err := runRegistryVersionUpdate(config, registryVersionUpdateParams{Port: port}, copilot.ToolInvocation{TraceContext: t.Context()})
			if err != nil {
				t.Fatalf("publication: %v; result=%+v; log=%s", err, result, readFile(t, result.Log))
			}
			if result.PortCommit == "" || result.VersionCommit == "" || result.PortCommit == result.VersionCommit {
				t.Fatalf("missing commit pair: %+v", result)
			}
			if count := runGitForTest(t, config.Workspace, "rev-list", "--count", before+"HEAD"); count != "2" {
				t.Fatalf("commit count = %s", count)
			}
			files := runGitForTest(t, config.Workspace, "show", "--format=", "--name-only", result.VersionCommit)
			if strings.Contains(files, "unrelated") || !strings.Contains(files, "baseline.json") || !strings.Contains(files, port+".json") {
				t.Fatalf("wrong version commit scope: %s", files)
			}
			second, err := runRegistryVersionUpdate(config, registryVersionUpdateParams{Port: port}, copilot.ToolInvocation{TraceContext: t.Context()})
			if err != nil || second.PortCommit != result.PortCommit || second.VersionCommit != result.VersionCommit {
				t.Fatalf("idempotent publication = %+v, %v", second, err)
			}
			if err := verifyRegistryVersion(config, port, t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRegistryPublicationRejectsUnpublishedRevisionBeforeCommit(t *testing.T) {
	config := newTestRuntimeConfig(t, "registry")
	initGitRepository(t, config.Workspace)
	createPortFixture(t, filepath.Join(config.Workspace, "ports"), "agent-version")
	writeFile(t, filepath.Join(config.Workspace, "ports", "agent-version", "vcpkg.json"), `{"name":"agent-version","version":"1.0.0","port-version":1}`)
	result, err := runRegistryVersionUpdate(config, registryVersionUpdateParams{Port: "agent-version"}, copilot.ToolInvocation{TraceContext: t.Context()})
	if err == nil || !strings.Contains(err.Error(), "port-version zero") || result.PortCommit != "" {
		t.Fatalf("unpublished revision = %+v, %v", result, err)
	}
	if staged := runGitForTest(t, config.Workspace, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("invalid publication staged files: %s", staged)
	}
}

func TestRegistryPublicationPreservesExistingIndex(t *testing.T) {
	config := newTestRuntimeConfig(t, "registry")
	initGitRepository(t, config.Workspace)
	createPortFixture(t, filepath.Join(config.Workspace, "ports"), "agent-version")
	path := filepath.Join(config.Workspace, "user.txt")
	writeFile(t, path, "user change")
	runGitForTest(t, config.Workspace, "add", "user.txt")
	before := runGitForTest(t, config.Workspace, "diff", "--cached")
	_, err := runRegistryVersionUpdate(config, registryVersionUpdateParams{Port: "agent-version"}, copilot.ToolInvocation{TraceContext: t.Context()})
	if err == nil || !strings.Contains(err.Error(), "staged") {
		t.Fatalf("publication error = %v", err)
	}
	if after := runGitForTest(t, config.Workspace, "diff", "--cached"); after != before {
		t.Fatal("user index changed")
	}
}

func init() {
	if os.Getenv("VCPKG_AGENTS_TEST_CHILD") != "1" {
		return
	}
	file, err := os.OpenFile(".command-lock", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Println("overlapping command")
		os.Exit(2)
	}
	file.Close()
	fmt.Println("child ready")
	if os.Getenv("VCPKG_AGENTS_TEST_WAIT") == "1" {
		time.Sleep(30 * time.Second)
	} else {
		time.Sleep(150 * time.Millisecond)
	}
	os.Remove(".command-lock")
	os.Exit(0)
}

func TestVcpkgCommandsSerializeAndCancel(t *testing.T) {
	config := testConfig(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config.Tools["vcpkg"] = executable
	config.VcpkgEnv.values = append(os.Environ(), "VCPKG_AGENTS_TEST_CHILD=1")
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			result, err := runVcpkgCommand(config, "list", vcpkgArguments{}, copilot.ToolInvocation{TraceContext: t.Context()})
			if err != nil || result.ExitCode != 0 {
				t.Errorf("serialized command = %+v, %v", result, err)
			}
		}()
	}
	wait.Wait()
	config.VcpkgEnv.values = append(config.VcpkgEnv.values, "VCPKG_AGENTS_TEST_WAIT=1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runVcpkgCommand(config, "list", vcpkgArguments{}, copilot.ToolInvocation{TraceContext: ctx})
		done <- err
	}()
	deadline := time.After(3 * time.Second)
	for !fileExists(filepath.Join(config.Workspace, ".command-lock")) {
		select {
		case <-deadline:
			t.Fatal("child did not start")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("active command ignored cancellation")
	}
	vcpkgCommandSlot <- struct{}{}
	defer func() { <-vcpkgCommandSlot }()
	if _, err := runVcpkgCommand(config, "list", vcpkgArguments{}, copilot.ToolInvocation{TraceContext: ctx}); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued cancellation = %v", err)
	}
}

func TestRepairLimitsAndManifestRoute(t *testing.T) {
	message := Handoff{Ports: []string{"agent-one[extra]"}, Triplet: "x64-windows"}
	limits := Options{MaxPortCycles: 1, MaxTripletEdits: 1}
	target, err := message.repairRoute("port-editor", "registry", limits)
	if err != nil || target != "port-editor" {
		t.Fatalf("first cycle = %q, %v", target, err)
	}
	reply := Handoff{Ports: []string{"agent-one"}, Triplet: "x64-windows"}
	reply.inherit(message)
	target, err = reply.repairRoute("port-editor", "registry", limits)
	if err != nil || target != "planner" || !strings.Contains(strings.Join(reply.Evidence, " "), "limit 1") {
		t.Fatalf("exhausted cycle = %q, %v, %+v", target, err, reply)
	}
	reply.edits = map[string]int{"x64-windows": 1}
	target, err = reply.repairRoute("triplet-editor", "registry", limits)
	if err != nil || target != "planner" {
		t.Fatalf("exhausted triplet = %q, %v", target, err)
	}
	target, err = message.repairRoute("port-editor", "manifest", limits)
	if err != nil || target != "planner" {
		t.Fatalf("manifest repair route = %q, %v", target, err)
	}
}

func TestRequestedSourceCannotSilentlyInstallOldVersion(t *testing.T) {
	config := newTestRuntimeConfig(t, "registry")
	root := createPortFixture(t, config.OverlayPorts[0], "agent-source")
	request := InstallRequest{Spec: "agent-source", Triplet: "x64-windows", Version: "2.0.0"}
	if err := verifyRequestedSource(config, request, "update"); err == nil {
		t.Fatal("old version satisfied an update")
	}
	request.Version = "1.0.0"
	if err := verifyRequestedSource(config, request, "update"); err != nil {
		t.Fatal(err)
	}
	request.Revision = strings.Repeat("a", 40)
	writeFile(t, filepath.Join(root, "portfile.cmake"), "# REF "+request.Revision+"\n")
	if err := verifyRequestedSource(config, request, "stable-commit"); err == nil {
		t.Fatal("comment was accepted as a selected source commit")
	}
	writeFile(t, filepath.Join(root, "portfile.cmake"), "vcpkg_from_github(\n    REF "+request.Revision+"\n)\n")
	if err := verifyRequestedSource(config, request, "stable-commit"); err != nil {
		t.Fatal(err)
	}
	message := Handoff{Mode: "update", Requests: []InstallRequest{{Spec: "agent-source", Triplet: "x64-windows"}}, commands: []commandRecord{{Command: "list"}}}
	reply := Handoff{Mode: "install", Requests: []InstallRequest{request}}
	reply.inherit(message)
	if reply.Mode != "update" || reply.Requests[0].Version != request.Version || len(reply.commands) != 1 {
		t.Fatalf("lost request/command evidence: %+v", reply)
	}
}

func TestVcpkgCommandArguments(t *testing.T) {
	config := testConfig(t)
	config.Tools["vcpkg"] = "vcpkg"
	for _, test := range []struct {
		name    string
		command string
		args    []string
		allowed bool
	}{
		{"install", "install", []string{"zlib:x64-windows", "--dry-run"}, true},
		{"remove", "remove", []string{"zlib", "--recurse"}, true},
		{"list", "list", []string{"zlib", "--x-json"}, true},
		{"unknown command", "version", nil, false},
		{"debug environment", "install", []string{"--debug-env"}, false},
		{"binary source", "install", []string{"--binarysource=clear"}, false},
		{"install root", "install", []string{"--x-install-root=C:/outside"}, false},
		{"multiline", "list", []string{"zlib\nother"}, false},
	} {
		if err := (vcpkgArguments{Args: test.args}).validate(config, test.command); (err == nil) != test.allowed {
			t.Errorf("%s: %v, allowed=%t", test.name, err, test.allowed)
		}
	}
	config.DryRun = true
	if err := (vcpkgArguments{Args: []string{"zlib"}}).validate(config, "install"); err == nil {
		t.Fatal("dry run permits real installation")
	}
	if err := (vcpkgArguments{Args: []string{"zlib", "--dry-run"}}).validate(config, "install"); err != nil {
		t.Fatalf("dry-run installation rejected: %v", err)
	}
	config.DryRun = false
	config.Scenario = "manifest"
	if err := (vcpkgArguments{Args: []string{"zlib"}}).validate(config, "remove"); err == nil {
		t.Fatal("manifest removal allowed")
	}
}
func TestVcpkgOutputPreserved(t *testing.T) {
	config := testConfig(t)
	if config.Tools["vcpkg"] == "" {
		t.Skip("vcpkg executable required")
	}
	args := append([]string{"list"}, config.vcpkgArgs("", false)...)
	command := exec.Command(config.Tools["vcpkg"], args...)
	command.Dir = config.Workspace
	command.Env = config.VcpkgEnv.CommandEnvironment()
	want, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("vcpkg reference: %v\n%s", err, want)
	}
	result, err := runVcpkgCommand(config, "list", vcpkgArguments{}, copilot.ToolInvocation{ToolName: vcpkgListTool.Name, TraceContext: context.Background()})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("command: %+v %v", result, err)
	}
	got, err := os.ReadFile(result.Log)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("vcpkg output changed:\ngot %q\nwant %q", got, want)
	}
}
func TestCommandLogKeepsDiagnosticsAndRedactsSecrets(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "log-*")
	if err != nil {
		t.Fatal(err)
	}
	writer := &safeLogWriter{file: file}
	text := "warning: original\r\nerror: original\nerror: original\ncredential=sensitive-value\n"
	if _, err := io.WriteString(writer, text); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	want := "warning: original\r\nerror: original\nerror: original\ncredential=***SECRET***\n"
	if string(got) != want {
		t.Fatalf("log = %q", got)
	}
}
func TestLiveAgentTeam(t *testing.T) {
	if os.Getenv("VCPKG_AGENTS_LIVE_TEST") != "1" {
		t.Skip("set VCPKG_AGENTS_LIVE_TEST=1 for a real SDK and vcpkg installation")
	}
	system := map[string]string{"windows": "windows", "linux": "linux", "darwin": "osx"}[runtime.GOOS]
	architecture := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	if system == "" || architecture == "" {
		t.Skip("no native acceptance triplet for this host")
	}
	triplet := architecture + "-" + system
	root := t.TempDir()
	executable := filepath.Join(root, "vcpkg-agents")
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", executable, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	for _, name := range []string{"downloads", "cache", "logs"} {
		mustMkdir(t, filepath.Join(root, name))
	}
	t.Setenv("VCPKG_DOWNLOADS", filepath.Join(root, "downloads"))
	t.Setenv("VCPKG_DEFAULT_BINARY_CACHE", filepath.Join(root, "cache"))
	t.Setenv("VCPKG_BINARY_SOURCES", "clear;files,"+filepath.Join(root, "cache")+",readwrite")
	t.Setenv("VCPKG_OVERLAY_PORTS", "")
	t.Setenv("VCPKG_OVERLAY_TRIPLETS", "")
	command := exec.CommandContext(t.Context(), executable, "--prompt", "Install zlib for "+triplet+".", "--write", "none",
		"--x-buildtrees-root", filepath.Join(root, "buildtrees"), "--x-packages-root", filepath.Join(root, "packages"),
		"--x-install-root", filepath.Join(root, "installed"), "--log-dir", filepath.Join(root, "logs"))
	command.Dir = root
	var output, diagnostics bytes.Buffer
	command.Stdout, command.Stderr = &output, &diagnostics
	if err := command.Run(); err != nil {
		t.Fatalf("team: %v\n%s\n%s", err, output.String(), diagnostics.String())
	}
	var report FinalReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil || report.Status != "finished" {
		t.Fatalf("report = %s; decode error = %v", output.String(), err)
	}
	if !fileExists(filepath.Join(root, "installed", triplet, "include", "zlib.h")) {
		t.Fatal("team claimed success without installing zlib.h")
	}
	for _, role := range []string{"environment-detector", "port-installer", "planner"} {
		if !strings.Contains(diagnostics.String(), "agent="+role) {
			t.Fatalf("%s did not participate:\n%s", role, diagnostics.String())
		}
	}
	t.Log(output.String())
}
