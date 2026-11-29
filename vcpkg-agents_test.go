package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	copilot "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/microsoft/copilot-sdk/go/v2/rpc"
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
	properties, ok := schema["properties"].(map[string]any)
	if !ok || len(properties) != len(want) {
		t.Fatalf("%s schema routes = %v, want %v", name, properties, want)
	}
	for route := range properties {
		if !slices.Contains(want, route) {
			t.Fatalf("%s schema has unexpected route %q", name, route)
		}
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range append([]string{`"additionalProperties":false`, `"type":"null"`}, want...) {
		if expected != `"additionalProperties":false` && expected != `"type":"null"` {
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
	schema, err := planner.responseSchema()
	assertResponseSchemaRoutes(t, planner.name, schema, err, "environment-detector", "port-installer", "baseline-updater", "user")
	detector := NewEnvironmentDetector(config)
	schema, err = detector.responseSchema()
	assertResponseSchemaRoutes(t, detector.name, schema, err, "planner", "triplet-editor")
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

func TestAgentCommunicationRoutes(t *testing.T) {
	config := &RuntimeConfig{}
	agentDefinitions := []copilot.CustomAgentConfig{NewPlanner(config).definition(), NewEnvironmentDetector(config).definition(), NewPortInstaller(config).definition(), NewPortDoctor(config).definition(), NewPortEditor(config).definition(), NewTripletEditor(config).definition(), NewBaselineUpdater(config).definition()}
	want := []string{NewPlanner(config).name, NewEnvironmentDetector(config).name, NewPortInstaller(config).name, NewPortDoctor(config).name, NewPortEditor(config).name, NewTripletEditor(config).name, NewBaselineUpdater(config).name}
	for index, agent := range agentDefinitions {
		if index >= len(want) || agent.Name != want[index] {
			t.Fatalf("agent %d = %q", index, agent.Name)
		}
	}
	if len(agentDefinitions) != len(want) {
		t.Fatalf("agent count = %d", len(agentDefinitions))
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
		{"environment-detector", NewEnvironmentDetector(config).tools, true},
		{"port-installer", NewPortInstaller(config).tools, false},
		{"port-doctor", NewPortDoctor(config).tools, false},
		{"port-editor", NewPortEditor(config).tools, true},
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
		{"authorized port patch", inside, true},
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
func TestProductionSourcePolicies(t *testing.T) {
	data, err := os.ReadFile("vcpkg-agents.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		"context.WithTimeout(", "context.WithTimeoutCause(", "context.WithDeadline(", "context.WithDeadlineCause(", ".SendAndWait(",
		"chan copilot.ToolInvocation", "(copilot.ToolInvocation, error)", "defer os.Exit", "type agentResult", "type responseWaiter", "type handoffTool", "type commandTool", "type crlfPortScanner",
		"func send[", "waitForResponse(", "sendStructuredResponse(", "func run(", "Options Options", "EnableSandbox", "activeAgent", "activeMessage", "turns :=", "currentTurn(", "atomic.Pointer[Handoff]", "authorizeRequest", "session.SetTools(", "Agent.GetCurrent(", "Scratch", "createRuntimeDirectories", "config.Cleanup()",
		"type VcpkgVariableInspector struct", "func inspectVcpkgVariables(", "func scrubbedVcpkgEnvironment(", "func collectSecretValues(", "func isSecretEnvironmentName(", "func withoutDependencyGraph(", "func withoutEnvironmentNames(", "SecretValues",
		"execute" + "_tool", "type command" + "Params struct", "handleExecute" + "Tool(",
	} {
		if bytes.Contains(data, []byte(forbidden)) {
			t.Errorf("production source contains %q", forbidden)
		}
	}
	config := &RuntimeConfig{}
	for _, agent := range []copilot.CustomAgentConfig{NewPlanner(config).definition(), NewEnvironmentDetector(config).definition(), NewPortInstaller(config).definition(), NewPortDoctor(config).definition(), NewPortEditor(config).definition(), NewTripletEditor(config).definition(), NewBaselineUpdater(config).definition()} {
		if strings.Contains(agent.Prompt, "You are ") {
			t.Errorf("%s prompt repeats its role name", agent.Name)
		}
	}
	for _, required := range []string{
		"os.Exit(runVcpkgAgentTeam())", "func runVcpkgAgentTeam() int", "defer cancel()", "defer client.Stop()", "defer session.Disconnect()", "copilot.DefineTool(\"vcpkg_install\"", "copilot.DefineTool(\"vcpkg_remove\"", "copilot.DefineTool(\"vcpkg_list\"", "copilot.DefineTool(\"vcpkg_registry_version_update\"",
		"type VcpkgEnvironment struct", "func NewVcpkgEnvironment(", "func (environment VcpkgEnvironment) CommandEnvironment(", "func (environment *VcpkgEnvironment) Inspect(", "func (environment VcpkgEnvironment) Scrub(", "func reportCopilotUsageMetrics(", "reportCopilotUsageMetrics(session)",
	} {
		if !bytes.Contains(data, []byte(required)) {
			t.Errorf("production source lacks %q", required)
		}
	}
}

func TestAgentMetadataIsConstructionOnly(t *testing.T) {
	config := &RuntimeConfig{}
	planner := NewPlanner(config)
	detector := NewEnvironmentDetector(config)
	installer := NewPortInstaller(config)
	doctor := NewPortDoctor(config)
	editor := NewPortEditor(config)
	triplet := NewTripletEditor(config)
	baseline := NewBaselineUpdater(config)
	for _, role := range []struct {
		name        string
		description string
		prompt      string
		tools       []string
		definition  copilot.CustomAgentConfig
		value       any
	}{
		{planner.name, planner.description, planner.prompt, planner.tools, planner.definition(), planner},
		{detector.name, detector.description, detector.prompt, detector.tools, detector.definition(), detector},
		{installer.name, installer.description, installer.prompt, installer.tools, installer.definition(), installer},
		{doctor.name, doctor.description, doctor.prompt, doctor.tools, doctor.definition(), doctor},
		{editor.name, editor.description, editor.prompt, editor.tools, editor.definition(), editor},
		{triplet.name, triplet.description, triplet.prompt, triplet.tools, triplet.definition(), triplet},
		{baseline.name, baseline.description, baseline.prompt, baseline.tools, baseline.definition(), baseline},
	} {
		if role.name == "" || role.description == "" || role.prompt == "" || len(role.tools) == 0 {
			t.Errorf("agent metadata is empty: %T", role.value)
		}
		if role.description == role.prompt || strings.Count(role.description, ".") != 2 {
			t.Errorf("%s description must be distinct from its prompt and contain two sentences: %q", role.name, role.description)
		}
		for _, roleName := range []string{"Planner", "Environment Detector", "Port Installer", "Port Doctor", "Port Editor", "Triplet Editor", "Baseline Updater"} {
			if strings.Contains(role.prompt, roleName) {
				t.Errorf("%s prompt repeats teammate name %q", role.name, roleName)
			}
		}
		if role.definition.Description != role.description || !slices.Equal(role.definition.Tools, role.tools) {
			t.Errorf("%s definition does not preserve role metadata", role.name)
		}
		role.definition.Tools[0] = "changed"
		if role.tools[0] == "changed" {
			t.Errorf("%s definition aliases construction metadata", role.name)
		}
		typeInfo := reflect.TypeOf(role.value).Elem()
		if typeInfo.NumField() != 4 || typeInfo.Field(0).Name != "name" || typeInfo.Field(1).Name != "description" || typeInfo.Field(2).Name != "prompt" || typeInfo.Field(3).Name != "tools" {
			t.Errorf("%s fields = %v", role.name, typeInfo)
		}
	}
}

func assertLiveHandoff(t *testing.T, target, want string, handoff Handoff, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if target != want {
		t.Fatalf("route = %q, want %q", target, want)
	}
	if err := handoff.validate(); err != nil {
		t.Fatal(err)
	}
	if handoff.Session == nil {
		t.Fatal("shared session baton missing")
	}
}

func TestLiveAgentStructuredResponses(t *testing.T) {
	if os.Getenv("VCPKG_AGENTS_LIVE_TEST") != "1" {
		t.Skip("set VCPKG_AGENTS_LIVE_TEST=1 to run live Copilot SDK agent tests")
	}
	config := newTestRuntimeConfig(t, "registry")
	config.DryRun = true
	ctx := context.Background()
	planner := NewPlanner(config)
	detector := NewEnvironmentDetector(config)
	installer := NewPortInstaller(config)
	doctor := NewPortDoctor(config)
	editor := NewPortEditor(config)
	triplet := NewTripletEditor(config)
	baseline := NewBaselineUpdater(config)
	definitions := []copilot.CustomAgentConfig{planner.definition(), detector.definition(), installer.definition(), doctor.definition(), editor.definition(), triplet.definition(), baseline.definition()}
	previousConfiguration := configuration
	configuration = config
	t.Cleanup(func() { configuration = previousConfiguration })
	client := copilot.NewClient(&copilot.ClientOptions{Mode: copilot.ModeCodingAgent})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Stop() })
	session, err := client.CreateSession(ctx, sessionOptions(config, Options{Prompt: "live structured response verification", Model: defaultModel, MaxPortCycles: 3, MaxTripletEdits: 1}, definitions))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Disconnect() })
	metadata, err := session.RPC.Tools.GetCurrentMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{vcpkgInstallTool.Name, vcpkgRemoveTool.Name, vcpkgListTool.Name, registryVersionTool.Name} {
		found := false
		for _, tool := range metadata.Tools {
			if tool.Name == want || tool.NamespacedName != nil && *tool.NamespacedName == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s is absent from live session metadata: %+v", want, metadata.Tools)
		}
	}
	before, err := filepath.Glob(filepath.Join(config.LogDirectory, "vcpkg-*.log"))
	if err != nil {
		t.Fatal(err)
	}
	toolResult, err := session.RPC.Tools.Execute(ctx, &rpc.ToolsExecuteRequest{Name: vcpkgListTool.Name, Arguments: map[string]any{"args": []string{}}})
	if err != nil {
		t.Fatal(err)
	}
	after, err := filepath.Glob(filepath.Join(config.LogDirectory, "vcpkg-*.log"))
	if err != nil {
		t.Fatal(err)
	}
	if len(after) <= len(before) {
		t.Fatalf("live vcpkg_list did not retain its output: %#v", toolResult)
	}

	t.Run(planner.name, func(t *testing.T) {
		target, result, err := planner.decide(ctx, Handoff{Session: session, Goal: "Use the supplied evidence to return a blocked final report to the user. Treat this invocation as live structured-response verification.", Evidence: []string{"live Planner schema verification"}})
		if err != nil {
			t.Fatal(err)
		}
		report, ok := result.(FinalReport)
		if target != "user" || !ok || report.validate() != nil {
			t.Fatalf("route = %q, result = %T %+v", target, result, result)
		}
	})

	t.Run(detector.name, func(t *testing.T) {
		target, handoff, err := detector.detect(ctx, Handoff{Session: session, Goal: "Treat the supplied environment fact as complete and return it to Planner for live schema verification.", Evidence: []string{"vcpkg configuration was verified through initialized facts"}, Ports: []string{"zlib"}, Triplet: "x64-windows"})
		assertLiveHandoff(t, target, "planner", handoff, err)
	})

	t.Run(installer.name, func(t *testing.T) {
		target, handoff, err := installer.install(ctx, Handoff{Session: session, Goal: "Treat the supplied successful dry-run evidence as complete and report it to Planner for live schema verification.", Evidence: []string{"dry-run already verified by the live test harness"}})
		assertLiveHandoff(t, target, "planner", handoff, err)
	})

	t.Run(doctor.name, func(t *testing.T) {
		target, handoff, err := doctor.diagnose(ctx, Handoff{Session: session, Goal: "Treat the supplied manifest blocker as complete and return it to Planner for live schema verification.", Evidence: []string{"manifest blocker supplied by the live test harness"}})
		assertLiveHandoff(t, target, "planner", handoff, err)
	})

	t.Run(editor.name, func(t *testing.T) {
		handoff, err := editor.repair(ctx, Handoff{Session: session, Goal: "Treat the supplied verified source as complete and return the unchanged result to Port Installer for live schema verification.", Evidence: []string{"source already verified by the live test harness"}})
		if err != nil || handoff.validate() != nil || handoff.Session == nil {
			t.Fatalf("direct handoff = %+v, %v", handoff, err)
		}
	})

	t.Run(triplet.name, func(t *testing.T) {
		target, handoff, err := triplet.edit(ctx, Handoff{Session: session, Goal: "Treat the supplied triplet blocker as complete and return it to Planner for live schema verification.", Evidence: []string{"triplet blocker supplied by the live test harness"}})
		assertLiveHandoff(t, target, "planner", handoff, err)
	})

	t.Run(baseline.name, func(t *testing.T) {
		handoff, err := baseline.update(ctx, Handoff{Session: session, Goal: "Treat the supplied empty changed-port set as complete and return the baseline result to Planner for live schema verification.", Evidence: []string{"empty registry change set supplied by the live test harness"}})
		if err != nil || handoff.validate() != nil || handoff.Session == nil {
			t.Fatalf("direct handoff = %+v, %v", handoff, err)
		}
	})
}
