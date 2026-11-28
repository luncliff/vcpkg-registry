package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	copilot "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/microsoft/copilot-sdk/go/v2/rpc"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/jsonschema-go/jsonschema"
)

type multiFlag []string

func (values *multiFlag) String() string {
	return strings.Join(*values, string(os.PathListSeparator))
}

func (values *multiFlag) Set(value string) error {
	*values = append(*values, value)
	return nil
}

type Options struct {
	Prompt          string
	Model           string
	Verbose         bool
	OverlayPorts    []string
	OverlayTriplets []string
	BuildtreesRoot  string
	PackagesRoot    string
	InstallRoot     string
	ManifestRoot    string
	VcpkgRoot       string
	LogRoot         string
	Write           []string
	MaxPortCycles   int
	MaxTripletEdits int
}

func ParseOptions(args []string) (Options, error) {
	var options Options
	var overlays, overlayTriplets, writes multiFlag
	fs := flag.NewFlagSet("vcpkg-agents", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&options.Prompt, "prompt", "", "prompt to drive the team (required)")
	fs.StringVar(&options.Model, "model", defaultModel, "single Copilot model used by all members")
	fs.BoolVar(&options.Verbose, "verbose", false, "enable DEBUG logging")
	fs.Var(&overlays, "overlay-ports", "explicit overlay ports folder; repeatable")
	fs.Var(&overlayTriplets, "overlay-triplets", "explicit overlay triplets folder; repeatable")
	fs.StringVar(&options.BuildtreesRoot, "x-buildtrees-root", "", "designated vcpkg buildtrees root")
	fs.StringVar(&options.PackagesRoot, "x-packages-root", "", "designated vcpkg packages root")
	fs.StringVar(&options.InstallRoot, "x-install-root", "", "designated vcpkg installed root")
	fs.StringVar(&options.ManifestRoot, "x-manifest-root", "", "manifest folder")
	fs.StringVar(&options.VcpkgRoot, "vcpkg-root", "", "vcpkg root")
	fs.StringVar(&options.LogRoot, "log-dir", "", "parent directory for retained command logs")
	fs.Var(&writes, "write", "write scope: ports,triplets,versions,manifest,overlays,create-overlays,commit; repeatable")
	fs.IntVar(&options.MaxPortCycles, "max-port-cycles", 3, "maximum failed cycles per port")
	fs.IntVar(&options.MaxTripletEdits, "max-triplet-edits", 1, "maximum triplet edits per triplet")
	if err := fs.Parse(args); err != nil {
		return Options{}, err
	}
	if strings.TrimSpace(options.Prompt) == "" {
		return Options{}, errors.New("--prompt is required")
	}
	if options.MaxPortCycles < 1 || options.MaxTripletEdits < 1 {
		return Options{}, errors.New("cycle and triplet-edit limits must be positive")
	}
	options.OverlayPorts = append([]string(nil), overlays...)
	options.OverlayTriplets = append([]string(nil), overlayTriplets...)
	for _, value := range writes {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				options.Write = append(options.Write, part)
			}
		}
	}
	allowedWriteScopes := map[string]bool{"ports": true, "triplets": true, "versions": true, "manifest": true, "overlays": true, "create-overlays": true, "commit": true}
	for _, scope := range options.Write {
		if !allowedWriteScopes[scope] {
			return Options{}, fmt.Errorf("unknown --write scope %q", scope)
		}
	}
	return options, nil
}
func SetupLogging(output io.Writer, verbose bool) {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(output, &slog.HandlerOptions{Level: level})))
}

type VariableStatus struct {
	Name      string `json:"name"`
	Set       bool   `json:"set"`
	Ready     bool   `json:"ready"`
	Secret    bool   `json:"secret,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Blocker   bool   `json:"blocker,omitempty"`
	Warning   bool   `json:"warning,omitempty"`
	SafeValue string `json:"value,omitempty"`
}
type ToolInfo struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}
type TripletFile struct {
	Name      string `json:"name"`
	Path      string `json:"path,omitempty"`
	Source    string `json:"source,omitempty"`
	Supported bool   `json:"supported,omitempty"`
	Error     string `json:"error,omitempty"`
}
type VcpkgRoots struct {
	Vcpkg      string `json:"vcpkg"`
	Buildtrees string `json:"buildtrees"`
	Downloads  string `json:"downloads"`
	Installed  string `json:"installed"`
	Packages   string `json:"packages"`
}
type RuntimeConfig struct {
	WorkingDirectory string
	Workspace        string
	ManifestRoot     string
	Scenario         string
	DryRun           bool
	Tools            map[string]string
	Roots            VcpkgRoots
	OverlayPorts     []string
	OverlayTriplets  []string
	HostTriplet      string
	Variables        []VariableStatus
	Warnings         []string
	Blockers         []string
	SecretValues     []string
	VcpkgEnv         []string
	InitialDirty     []string
	Scratch          string
	LogDirectory     string
	WriteScopes      map[string]bool
}
type vcpkgConfiguration struct {
	Buildtrees          string `json:"buildtrees"`
	Downloads           string `json:"downloads"`
	HostTriplet         string `json:"host-triplet"`
	Installed           string `json:"installed"`
	ManifestModeEnabled bool   `json:"manifest-mode-enabled"`
	Packages            string `json:"packages"`
	VcpkgRoot           string `json:"vcpkg-root"`
}

func LoadRuntimeConfig(options Options) (*RuntimeConfig, error) {
	wd, workspace, toolPaths, err := discoverRuntimePaths()
	if err != nil {
		return nil, err
	}
	manifestRoot := strings.TrimSpace(options.ManifestRoot)
	if manifestRoot != "" && !filepath.IsAbs(manifestRoot) {
		manifestRoot = filepath.Join(wd, manifestRoot)
	}
	if manifestRoot == "" {
		manifestRoot = findManifestRoot(wd)
	}
	manifestRoot = cleanPath(manifestRoot)
	vcpkgPath := toolPaths["vcpkg"]
	if vcpkgPath == "" {
		return nil, errors.New("vcpkg was not found on PATH")
	}
	copilotPath, err := copilotCLIPath()
	if err != nil {
		return nil, err
	}
	if copilotPath != "" {
		toolPaths["copilot"] = copilotPath
	}
	secretValues := collectSecretValues()
	env := scrubbedVcpkgEnvironment(os.Environ(), nil)
	printed, printOutput, printErr := loadVcpkgConfiguration(options, wd, manifestRoot, vcpkgPath, env)
	roots := printed.roots(options, vcpkgPath)
	scratch, logDirectory, err := createRuntimeDirectories(options.LogRoot)
	if err != nil {
		return nil, err
	}
	overlays := existingCleanPaths(append(append([]string(nil), options.OverlayPorts...), splitPathList(os.Getenv("VCPKG_OVERLAY_PORTS"))...))
	overlayTriplets := existingCleanPaths(append(append([]string(nil), options.OverlayTriplets...), splitPathList(os.Getenv("VCPKG_OVERLAY_TRIPLETS"))...))
	scenario, overlays, overlayTriplets := resolveScenario(printed.ManifestModeEnabled, manifestRoot, workspace, overlays, overlayTriplets)
	variables, warnings, blockers := inspectVcpkgVariables()
	if envRoot := cleanPath(os.Getenv("VCPKG_ROOT")); envRoot != "" && roots.Vcpkg != "" && !samePath(envRoot, roots.Vcpkg) {
		warnings = append(warnings, "VCPKG_ROOT differs from the root resolved by vcpkg: vcpkg ignores the mismatching value")
	}
	if printErr != nil {
		diagnostic := redactText(string(printOutput), secretValues)
		if diagnostic == "" {
			diagnostic = printErr.Error()
		}
		blockers = append(blockers, diagnostic)
	}
	writeScopes := resolvedWriteScopes(options.Write, scenario)
	if len(writeScopes) == 0 {
		writeScopes = defaultWriteScopes(scenario)
	}
	if scenario == "registry" && (writeScopes["versions"] || writeScopes["commit"]) && !isDryRunPrompt(options.Prompt) {
		blockers = append(blockers, registryVersionPreconditions(workspace, toolPaths["git"])...)
	}
	return &RuntimeConfig{
		WorkingDirectory: wd,
		Workspace:        workspace,
		ManifestRoot:     manifestRoot,
		Scenario:         scenario,
		DryRun:           isDryRunPrompt(options.Prompt),
		Tools:            toolPaths,
		Roots:            roots,
		OverlayPorts:     overlays,
		OverlayTriplets:  overlayTriplets,
		HostTriplet:      printed.HostTriplet,
		Variables:        variables,
		Warnings:         uniqueStrings(warnings),
		Blockers:         uniqueStrings(blockers),
		SecretValues:     secretValues,
		VcpkgEnv:         env,
		InitialDirty:     gitDirtyPaths(workspace, toolPaths["git"]),
		Scratch:          scratch,
		LogDirectory:     logDirectory,
		WriteScopes:      writeScopes,
	}, nil
}

func discoverRuntimePaths() (string, string, map[string]string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", "", nil, err
	}
	wd, _ = filepath.Abs(wd)
	tools := make(map[string]string)
	for _, name := range []string{"vcpkg", "git", "gh", "cmake", "ninja", "pwsh", "powershell", "bash", "curl", "tar", "zip", "unzip", "python", "meson", "pkg-config", "winget", "choco", "apt-cache", "brew"} {
		if path, pathErr := exec.LookPath(name); pathErr == nil {
			tools[name], _ = filepath.Abs(path)
		}
	}
	workspace := wd
	if tools["git"] != "" {
		out, gitErr := exec.CommandContext(context.Background(), tools["git"], "-C", wd, "rev-parse", "--show-toplevel").Output()
		if gitErr == nil {
			workspace = filepath.Clean(strings.TrimSpace(string(out)))
		}
	}
	return wd, workspace, tools, nil
}

func loadVcpkgConfiguration(options Options, wd, manifestRoot, vcpkgPath string, env []string) (vcpkgConfiguration, []byte, error) {
	printArgs := []string{"z-print-config", "--disable-metrics"}
	if options.VcpkgRoot != "" {
		printArgs = append(printArgs, "--vcpkg-root="+cleanPath(options.VcpkgRoot))
	}
	if options.BuildtreesRoot != "" {
		printArgs = append(printArgs, "--x-buildtrees-root="+cleanPath(options.BuildtreesRoot))
	}
	if options.PackagesRoot != "" {
		printArgs = append(printArgs, "--x-packages-root="+cleanPath(options.PackagesRoot))
	}
	if options.InstallRoot != "" {
		printArgs = append(printArgs, "--x-install-root="+cleanPath(options.InstallRoot))
	}
	if manifestRoot != "" {
		printArgs = append(printArgs, "--x-manifest-root="+manifestRoot)
	}
	ctx := context.Background()
	cmd := exec.CommandContext(ctx, vcpkgPath, printArgs...)
	cmd.Dir = wd
	cmd.Env = env
	printOutput, printErr := cmd.CombinedOutput()
	var printed vcpkgConfiguration
	_ = json.Unmarshal(printOutput, &printed)
	return printed, printOutput, printErr
}

func (printed vcpkgConfiguration) roots(options Options, vcpkgPath string) VcpkgRoots {
	roots := VcpkgRoots{
		Vcpkg:      cleanPath(firstNonEmpty(printed.VcpkgRoot, options.VcpkgRoot, os.Getenv("VCPKG_ROOT"))),
		Buildtrees: cleanPath(firstNonEmpty(printed.Buildtrees, options.BuildtreesRoot)),
		Downloads:  cleanPath(printed.Downloads),
		Installed:  cleanPath(firstNonEmpty(printed.Installed, options.InstallRoot)),
		Packages:   cleanPath(firstNonEmpty(printed.Packages, options.PackagesRoot)),
	}
	if roots.Vcpkg == "" {
		roots.Vcpkg = filepath.Dir(vcpkgPath)
	}
	if roots.Buildtrees == "" {
		roots.Buildtrees = filepath.Join(roots.Vcpkg, "buildtrees")
	}
	if roots.Downloads == "" {
		roots.Downloads = filepath.Join(roots.Vcpkg, "downloads")
	}
	if roots.Installed == "" {
		roots.Installed = filepath.Join(roots.Vcpkg, "installed")
	}
	if roots.Packages == "" {
		roots.Packages = filepath.Join(roots.Vcpkg, "packages")
	}
	return roots
}

func createRuntimeDirectories(logRoot string) (string, string, error) {
	scratch, err := os.MkdirTemp("", "vcpkg-agents-")
	if err != nil {
		return "", "", err
	}
	logDirectory := filepath.Join(scratch, "logs")
	if logRoot != "" {
		root := cleanPath(logRoot)
		if err = os.MkdirAll(root, 0o700); err == nil {
			logDirectory, err = os.MkdirTemp(root, "vcpkg-agents-logs-")
		}
	} else {
		err = os.MkdirAll(logDirectory, 0o700)
	}
	if err != nil {
		_ = os.RemoveAll(scratch)
		return "", "", fmt.Errorf("create command log directory: %w", err)
	}
	return scratch, logDirectory, nil
}

func resolveScenario(manifestMode bool, manifestRoot, workspace string, overlays, overlayTriplets []string) (string, []string, []string) {
	if manifestMode || manifestRoot != "" {
		return "manifest", overlays, overlayTriplets
	}
	if isDir(filepath.Join(workspace, "ports")) && fileExists(filepath.Join(workspace, "versions", "baseline.json")) {
		if !containsPath(overlays, filepath.Join(workspace, "ports")) {
			overlays = append([]string{filepath.Join(workspace, "ports")}, overlays...)
		}
		if isDir(filepath.Join(workspace, "triplets")) && !containsPath(overlayTriplets, filepath.Join(workspace, "triplets")) {
			overlayTriplets = append([]string{filepath.Join(workspace, "triplets")}, overlayTriplets...)
		}
		return "registry", overlays, overlayTriplets
	}
	return "registry", overlays, overlayTriplets
}
func (c *RuntimeConfig) Cleanup() error {
	return os.RemoveAll(c.Scratch)
}
func findManifestRoot(start string) string {
	dir := start
	for {
		if fileExists(filepath.Join(dir, "vcpkg.json")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
func copilotCLIPath() (string, error) {
	if path := os.Getenv("COPILOT_CLI_PATH"); path != "" {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(absolute); err == nil {
			return absolute, nil
		}
		return "", fmt.Errorf("COPILOT_CLI_PATH does not exist: %s", path)
	}
	path, err := exec.LookPath("copilot")
	if err != nil {
		return "", nil
	}
	return filepath.Abs(path)
}
func splitPathList(value string) []string {
	var paths []string
	for _, entry := range filepath.SplitList(value) {
		entry = strings.TrimSpace(entry)
		if entry != "" {
			paths = append(paths, entry)
		}
	}
	return paths
}
func existingCleanPaths(paths []string) []string {
	seen := make(map[string]struct{})
	var result []string
	for _, path := range paths {
		path = cleanPath(path)
		if path == "" {
			continue
		}
		key := strings.ToLower(path)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if isDir(path) {
			result = append(result, path)
		}
	}
	return result
}

func registryVersionPreconditions(workspace, gitPath string) []string {
	if gitPath == "" {
		return []string{"git is required for registry port and version commits"}
	}
	ctx := context.Background()
	if output, err := exec.CommandContext(ctx, gitPath, "-C", workspace, "rev-parse", "--is-inside-work-tree").CombinedOutput(); err != nil || strings.TrimSpace(string(output)) != "true" {
		return []string{"registry is not a git working tree"}
	}
	var blockers []string
	output, err := exec.CommandContext(ctx, gitPath, "-C", workspace, "config", "--get", "core.autocrlf").Output()
	autocrlf := strings.TrimSpace(string(output))
	if runtime.GOOS == "windows" && err == nil && strings.EqualFold(autocrlf, "true") {
		blockers = append(blockers, "core.autocrlf=true can make vcpkg x-add-version record a different port tree")
	}
	_ = filepath.WalkDir(filepath.Join(workspace, "ports"), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".json", ".cmake", ".patch", ".diff":
		default:
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr == nil && bytes.Contains(data, []byte("\r\n")) {
			blockers = append(blockers, "CRLF port file can make x-add-version format or git-tree checks fail: "+path)
			if len(blockers) >= 4 {
				return filepath.SkipAll
			}
		}
		return nil
	})
	return uniqueStrings(blockers)
}
func gitDirtyPaths(workspace, gitPath string) []string {
	if gitPath == "" {
		return nil
	}
	ctx := context.Background()
	output, err := exec.CommandContext(ctx, gitPath, "-C", workspace, "status", "--porcelain=v1", "--untracked-files=all").Output()
	if err != nil {
		return nil
	}
	var result []string
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if len(line) < 4 {
			continue
		}
		path := strings.TrimSpace(line[3:])
		if rename := strings.Index(path, " -> "); rename >= 0 {
			path = path[rename+4:]
		}
		if path != "" {
			result = append(result, filepath.Join(workspace, filepath.FromSlash(path)))
		}
	}
	return uniquePaths(result)
}
func cleanPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(absolute)
}
func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
func samePath(left, right string) bool {
	left, right = canonicalPath(left), canonicalPath(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}
func containsPath(paths []string, target string) bool {
	for _, path := range paths {
		if samePath(path, target) {
			return true
		}
	}
	return false
}
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{})
	var result []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}
func resolvedWriteScopes(requested []string, scenario string) map[string]bool {
	result := defaultWriteScopes(scenario)
	if len(requested) == 0 {
		return result
	}
	allowed := map[string]bool{"ports": true, "triplets": true, "versions": true, "manifest": true, "overlays": true, "create-overlays": true, "commit": true}
	explicit := make(map[string]bool)
	for _, scope := range requested {
		if !allowed[scope] {
			continue
		}
		explicit[scope] = true
	}
	return explicit
}
func defaultWriteScopes(scenario string) map[string]bool {
	if scenario == "manifest" {
		return map[string]bool{"manifest": true, "overlays": true}
	}
	return map[string]bool{"ports": true, "triplets": true, "versions": true, "commit": true}
}
func inspectVcpkgVariables() ([]VariableStatus, []string, []string) {
	names := []string{"VCPKG_ROOT", "VCPKG_DOWNLOADS", "VCPKG_DEFAULT_TRIPLET", "VCPKG_DEFAULT_HOST_TRIPLET", "VCPKG_OVERLAY_PORTS", "VCPKG_OVERLAY_TRIPLETS", "VCPKG_BINARY_SOURCES", "VCPKG_DEFAULT_BINARY_CACHE", "VCPKG_BINARY_CACHE_COMPRESSION_LEVEL", "VCPKG_NUGET_REPOSITORY", "VCPKG_USE_NUGET_CACHE", "VCPKG_FEATURE_FLAGS", "VCPKG_KEEP_ENV_VARS", "VCPKG_MAX_CONCURRENCY", "VCPKG_FORCE_SYSTEM_BINARIES", "VCPKG_FORCE_DOWNLOADED_BINARIES", "VCPKG_DISABLE_METRICS", "VCPKG_NO_CI", "X_VCPKG_ASSET_SOURCES", "X_VCPKG_REGISTRIES_CACHE", "X_VCPKG_RECURSIVE_DATA"}
	if runtime.GOOS == "windows" {
		names = append(names, "VCPKG_VISUAL_STUDIO_PATH")
	}
	extra := make(map[string]struct{}, len(names))
	for _, name := range os.Environ() {
		key := strings.SplitN(name, "=", 2)[0]
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "VCPKG_") || strings.HasPrefix(upper, "X_VCPKG_") {
			extra[upper] = struct{}{}
		}
	}
	for name := range extra {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var statuses []VariableStatus
	var warnings []string
	var blockers []string
	for _, name := range names {
		value, set := os.LookupEnv(name)
		status := VariableStatus{Name: name, Set: set, Ready: !set}
		if !set {
			statuses = append(statuses, status)
			continue
		}
		status.Secret = isSecretEnvironmentName(name) || name == "VCPKG_BINARY_SOURCES" || name == "X_VCPKG_ASSET_SOURCES" || name == "VCPKG_NUGET_REPOSITORY" || name == "X_VCPKG_RECURSIVE_DATA"
		switch name {
		case "VCPKG_DEFAULT_TRIPLET", "VCPKG_DEFAULT_HOST_TRIPLET", "VCPKG_DOWNLOADS":
			status.Ready = strings.TrimSpace(value) != ""
			if !status.Ready {
				status.Blocker = true
				status.Summary = "set but empty"
				blockers = append(blockers, name+" is set but empty")
			} else {
				status.SafeValue = value
			}
		case "VCPKG_DEFAULT_BINARY_CACHE", "X_VCPKG_REGISTRIES_CACHE", "VCPKG_VISUAL_STUDIO_PATH":
			if value == "" {
				status.Ready = true
			} else if !filepath.IsAbs(value) || !isDir(value) {
				status.Ready = false
				status.Blocker = true
				status.Summary = "must be an existing absolute folder"
				blockers = append(blockers, name+" does not name an existing absolute folder")
			} else {
				status.Ready, _ = writableFolder(value)
				if !status.Ready {
					status.Blocker = true
					status.Summary = "folder is not writable"
					blockers = append(blockers, name+" is not writable")
				}
				status.SafeValue = value
			}
		case "VCPKG_MAX_CONCURRENCY":
			n, err := strconv.Atoi(value)
			status.Ready = err == nil && n > 0
			if !status.Ready {
				status.Blocker = true
				status.Summary = "must be a positive integer"
				blockers = append(blockers, name+" is not a positive integer")
			} else {
				status.SafeValue = value
			}
		case "VCPKG_BINARY_CACHE_COMPRESSION_LEVEL":
			status.Ready = len(value) == 1 && value[0] >= '0' && value[0] <= '9'
			if !status.Ready {
				status.Blocker = true
				status.Summary = "must be exactly one digit from 0 to 9"
				blockers = append(blockers, name+" is invalid")
			} else {
				status.SafeValue = value
			}
		case "VCPKG_FEATURE_FLAGS":
			status.Ready = true
			status.SafeValue = value
			if strings.Contains(value, "dependencygraph") {
				warnings = append(warnings, "vcpkg dependencygraph is disabled by the harness; the team never performs remote dependency-graph writes")
				status.Warning = true
			}
			if strings.Contains(value, "binarycaching") || strings.Contains(value, "registries") || strings.Contains(value, "versions") || strings.Contains(value, "manifests") {
				warnings = append(warnings, "legacy VCPKG_FEATURE_FLAGS values are no-ops; those features are enabled by default")
				status.Warning = true
			}
		default:
			status.Ready = true
			if !status.Secret {
				status.SafeValue = value
			}
			if name == "VCPKG_BINARY_SOURCES" && strings.Contains(value, "x-gha") {
				status.Warning = true
				warnings = append(warnings, "VCPKG_BINARY_SOURCES contains removed provider x-gha")
			}
			if name == "VCPKG_KEEP_ENV_VARS" && value != "" {
				status.Warning = true
				warnings = append(warnings, "VCPKG_KEEP_ENV_VARS adds untracked build inputs")
			}
		}
		statuses = append(statuses, status)
	}
	return statuses, uniqueStrings(warnings), uniqueStrings(blockers)
}
func writableFolder(root string) (bool, string) {
	if !isDir(root) {
		return false, ""
	}
	file, err := os.CreateTemp(root, ".vcpkg-agents-access-*")
	if err != nil {
		return false, ""
	}
	name := file.Name()
	_ = file.Close()
	_ = os.Remove(name)
	return true, name
}
func collectSecretValues() []string {
	names := []string{"VCPKG_BINARY_SOURCES", "X_VCPKG_ASSET_SOURCES", "X_VCPKG_RECURSIVE_DATA", "VCPKG_NUGET_REPOSITORY", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "GITHUB_TOKEN", "GH_TOKEN"}
	seen := make(map[string]struct{})
	var values []string
	for _, pair := range os.Environ() {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) != 2 {
			continue
		}
		name, value := parts[0], parts[1]
		if slices.Contains(names, name) || isSecretEnvironmentName(name) {
			if value == "" {
				continue
			}
			if _, ok := seen[value]; !ok {
				seen[value] = struct{}{}
				values = append(values, value)
			}
		}
	}
	return values
}
func isSecretEnvironmentName(name string) bool {
	upper := strings.ToUpper(name)
	for _, word := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "ACCESS_KEY", "PRIVATE_KEY"} {
		if strings.Contains(upper, word) {
			return true
		}
	}
	return false
}
func scrubbedVcpkgEnvironment(environment []string, extra []string) []string {
	keepExact := map[string]bool{"PATH": true, "PATHEXT": true, "SYSTEMROOT": true, "COMSPEC": true, "WINDIR": true, "PROGRAMDATA": true, "SYSTEMDRIVE": true, "HOME": true, "USERPROFILE": true, "HOMEDRIVE": true, "HOMEPATH": true, "TEMP": true, "TMP": true, "TMPDIR": true, "APPDATA": true, "LOCALAPPDATA": true, "XDG_CACHE_HOME": true, "XDG_CONFIG_HOME": true, "LANG": true, "LC_ALL": true, "CC": true, "CXX": true, "SDKROOT": true, "MACOSX_DEPLOYMENT_TARGET": true, "JAVA_HOME": true, "ANDROID_HOME": true, "ANDROID_NDK_HOME": true, "ANDROID_NDK": true, "ANDROID_NDK_ROOT": true, "NDK_ROOT": true, "VULKAN_SDK": true, "ONEAPI_ROOT": true, "CUDA_TOOLKIT_ROOT_DIR": true, "GIT_SSH": true, "GIT_ASKPASS": true, "SSH_AUTH_SOCK": true, "HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true, "http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true, "CURL_CA_BUNDLE": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "PKG_CONFIG_PATH": true, "CMAKE_PREFIX_PATH": true, "CMAKE_TOOLCHAIN_FILE": true}
	vcpkgNames := map[string]bool{"VCPKG_ROOT": true, "VCPKG_DOWNLOADS": true, "VCPKG_DEFAULT_TRIPLET": true, "VCPKG_DEFAULT_HOST_TRIPLET": true, "VCPKG_OVERLAY_PORTS": true, "VCPKG_OVERLAY_TRIPLETS": true, "VCPKG_BINARY_SOURCES": true, "VCPKG_DEFAULT_BINARY_CACHE": true, "VCPKG_BINARY_CACHE_COMPRESSION_LEVEL": true, "VCPKG_NUGET_REPOSITORY": true, "VCPKG_USE_NUGET_CACHE": true, "VCPKG_FEATURE_FLAGS": true, "VCPKG_KEEP_ENV_VARS": true, "VCPKG_MAX_CONCURRENCY": true, "VCPKG_FORCE_SYSTEM_BINARIES": true, "VCPKG_FORCE_DOWNLOADED_BINARIES": true, "VCPKG_DISABLE_METRICS": true, "VCPKG_NO_CI": true, "VCPKG_VISUAL_STUDIO_PATH": true, "X_VCPKG_ASSET_SOURCES": true, "X_VCPKG_REGISTRIES_CACHE": true, "X_VCPKG_RECURSIVE_DATA": true, "X_VCPKG_NUGET_ID_PREFIX": true, "VCPKG_ENV_PASSTHROUGH": true, "VCPKG_ENV_PASSTHROUGH_UNTRACKED": true}
	keepFromTriplet := make(map[string]bool)
	for _, name := range splitPathList(os.Getenv("VCPKG_KEEP_ENV_VARS")) {
		keepFromTriplet[name] = true
	}
	result := append([]string(nil), extra...)
	seen := make(map[string]struct{})
	for _, pair := range result {
		name := strings.SplitN(pair, "=", 2)[0]
		seen[name] = struct{}{}
	}
	for _, pair := range environment {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) != 2 {
			continue
		}
		name, upper := parts[0], strings.ToUpper(parts[0])
		if strings.HasPrefix(upper, "GITHUB_") || upper == "GH_TOKEN" {
			continue
		}
		keep := keepExact[name] || (runtime.GOOS == "windows" && keepExact[upper]) || vcpkgNames[upper] || keepFromTriplet[name] || strings.HasPrefix(upper, "PROGRAMFILES") || strings.HasPrefix(upper, "COMMONPROGRAMFILES") || strings.HasPrefix(upper, "CUDA_PATH")
		if !keep {
			continue
		}
		if upper == "VCPKG_FEATURE_FLAGS" {
			pair = name + "=" + withoutDependencyGraph(parts[1])
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		result = append(result, pair)
	}
	return result
}
func withoutDependencyGraph(value string) string {
	var result []string
	disabled := false
	for _, flag := range strings.Split(value, ",") {
		flag = strings.TrimSpace(flag)
		switch flag {
		case "dependencygraph":
			continue
		case "-dependencygraph":
			disabled = true
		}
		if flag != "" {
			result = append(result, flag)
		}
	}
	if !disabled {
		result = append(result, "-dependencygraph")
	}
	return strings.Join(result, ",")
}

var secretPatterns = []*regexp.Regexp{regexp.MustCompile(`(?i)([?&](?:sig|token|key|secret|password|passwd|credential)=)[^&\s]+`), regexp.MustCompile(`(?i)\b(authorization|token|secret|password|passwd|credential)\s*[:=]\s*[^\s,;]+`), regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9_]{16,}\b`), regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{16,}\b`), regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)}

func redactSecretMatch(match string) string {
	if parts := strings.IndexAny(match, "=:"); parts >= 0 {
		return match[:parts+1] + "***SECRET***"
	}
	return "***SECRET***"
}

func redactText(text string, known []string) string {
	for _, secret := range known {
		if len(secret) < 6 {
			continue
		}
		text = strings.ReplaceAll(text, secret, "***SECRET***")
	}
	for _, pattern := range secretPatterns {
		text = pattern.ReplaceAllStringFunc(text, redactSecretMatch)
	}
	return text
}
func canonicalPath(path string) string {
	resolved, err := canonicalPathStrict(path)
	if err == nil {
		return resolved
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(absolute)
}
func canonicalPathStrict(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	absolute = filepath.Clean(absolute)
	current := absolute
	var tail []string
	for {
		info, lstatErr := os.Lstat(current)
		switch {
		case lstatErr == nil && info.Mode()&os.ModeSymlink != 0:
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", fmt.Errorf("unresolved symlink %s: %w", current, err)
			}
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		case lstatErr == nil:
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		case !errors.Is(lstatErr, os.ErrNotExist):
			return "", lstatErr
		}
		parent := filepath.Dir(current)
		if parent == current {
			return absolute, nil
		}
		tail = append(tail, filepath.Base(current))
		current = parent
	}
}
func insideAny(path string, roots []string) bool {
	path, pathErr := canonicalPathStrict(path)
	if pathErr != nil {
		return false
	}
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		resolvedRoot, err := canonicalPathStrict(root)
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(resolvedRoot, path)
		if err != nil {
			continue
		}
		if relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative) {
			return true
		}
	}
	return false
}
func configReadRoots(config *RuntimeConfig) []string {
	roots := []string{config.Workspace, config.WorkingDirectory, config.ManifestRoot, config.Scratch, config.LogDirectory, config.Roots.Vcpkg, config.Roots.Buildtrees, config.Roots.Downloads, config.Roots.Installed, config.Roots.Packages}
	roots = append(roots, config.OverlayPorts...)
	roots = append(roots, config.OverlayTriplets...)
	for name, path := range config.Tools {
		if name == "copilot" || path == "" {
			continue
		}
		roots = append(roots, filepath.Dir(path))
	}
	return uniquePaths(roots)
}
func uniquePaths(paths []string) []string {
	seen := make(map[string]struct{})
	var result []string
	for _, path := range paths {
		path = cleanPath(path)
		if path == "" {
			continue
		}
		key := canonicalPath(path)
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, path)
	}
	return result
}
func (c *RuntimeConfig) allowed(scope string) bool {
	return c.WriteScopes[scope]
}
func (c *RuntimeConfig) writeSummary() string {
	var scopes []string
	for name, allowed := range c.WriteScopes {
		if allowed {
			scopes = append(scopes, name)
		}
	}
	slices.Sort(scopes)
	return strings.Join(scopes, ",")
}
func commandIdentifier(command string) string {
	name := filepath.Base(strings.Trim(strings.TrimSpace(command), `"'`))
	return strings.TrimSuffix(strings.ToLower(name), ".exe")
}
func allowURL(raw string, hosts []string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	for _, allowed := range hosts {
		allowed = strings.ToLower(strings.TrimSpace(allowed))
		if allowed == "*" || host == allowed || strings.HasSuffix(host, "."+allowed) {
			return true
		}
	}
	return false
}
func safeURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<invalid URL>"
	}
	return parsed.Scheme + "://" + parsed.Host
}
func redactValue(value any, secrets []string) any {
	switch value := value.(type) {
	case string:
		return redactText(value, secrets)
	case []any:
		copyValue := make([]any, len(value))
		for index, item := range value {
			copyValue[index] = redactValue(item, secrets)
		}
		return copyValue
	case map[string]any:
		copyValue := make(map[string]any, len(value))
		for key, item := range value {
			copyValue[key] = redactValue(item, secrets)
		}
		return copyValue
	default:
		data, err := json.Marshal(value)
		if err != nil {
			return value
		}
		text := redactText(string(data), secrets)
		if text == string(data) {
			return value
		}
		return text
	}
}
func reflectEqual(left, right any) bool {
	leftBytes, leftErr := json.Marshal(left)
	rightBytes, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftBytes, rightBytes)
}
func withoutEnvironmentNames(environment []string, names ...string) []string {
	denied := make(map[string]bool, len(names))
	for _, name := range names {
		denied[strings.ToUpper(name)] = true
	}
	result := make([]string, 0, len(environment))
	for _, pair := range environment {
		name := strings.ToUpper(strings.SplitN(pair, "=", 2)[0])
		if !denied[name] {
			result = append(result, pair)
		}
	}
	return result
}

var ghReadPrefixes = [][]string{{"api", "--method", "GET"}, {"api", "-X", "GET"}, {"api"}, {"search", "issues"}, {"search", "prs"}, {"search", "code"}, {"issue", "view"}, {"pr", "view"}, {"pr", "diff"}, {"release", "list"}, {"release", "view"}, {"auth", "status"}}

func isReadOnlyGH(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == "api" {
		methodSeen := false
		for index, arg := range args {
			if arg == "graphql" {
				return false
			}
			if method, ok := strings.CutPrefix(arg, "--method="); ok {
				if methodSeen || !strings.EqualFold(method, "GET") {
					return false
				}
				methodSeen = true
				continue
			}
			if method, ok := strings.CutPrefix(arg, "-X"); ok && method != "" {
				if methodSeen || !strings.EqualFold(method, "GET") {
					return false
				}
				methodSeen = true
				continue
			}
			switch arg {
			case "--method", "-X":
				if methodSeen || index+1 >= len(args) || strings.ToUpper(args[index+1]) != "GET" {
					return false
				}
				methodSeen = true
			case "--input", "-F", "--field", "-f", "--raw-field", "--upload-file":
				return false
			}
		}
		return true
	}
	for _, prefix := range ghReadPrefixes {
		if len(prefix) == 1 && prefix[0] == "api" {
			continue
		}
		if len(args) >= len(prefix) && slices.Equal(args[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

type safeLogWriter struct {
	mu      sync.Mutex
	file    *os.File
	secrets []string
	pending strings.Builder
}

func (w *safeLogWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	original := len(data)
	w.pending.Write(data)
	value := w.pending.String()
	for {
		index := strings.IndexByte(value, '\n')
		if index < 0 {
			break
		}
		line := value[:index+1]
		if _, err := io.WriteString(w.file, redactText(line, w.secrets)); err != nil {
			return 0, err
		}
		value = value[index+1:]
	}
	w.pending.Reset()
	w.pending.WriteString(value)
	return original, nil
}
func (w *safeLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending.Len() > 0 {
		_, _ = io.WriteString(w.file, redactText(w.pending.String(), w.secrets))
		w.pending.Reset()
	}
	return w.file.Close()
}
func (config *RuntimeConfig) vcpkgArgs(triplet string, classic bool) []string {
	args := []string{"--disable-metrics"}
	if config.Roots.Vcpkg != "" {
		args = append(args, "--vcpkg-root="+config.Roots.Vcpkg)
	}
	if config.Roots.Buildtrees != "" {
		args = append(args, "--x-buildtrees-root="+config.Roots.Buildtrees)
	}
	if config.Roots.Packages != "" {
		args = append(args, "--x-packages-root="+config.Roots.Packages)
	}
	if config.Roots.Installed != "" {
		args = append(args, "--x-install-root="+config.Roots.Installed)
	}
	if config.Roots.Downloads != "" {
		args = append(args, "--downloads-root="+config.Roots.Downloads)
	}
	for _, overlay := range config.OverlayPorts {
		args = append(args, "--overlay-ports="+overlay)
	}
	for _, overlay := range config.OverlayTriplets {
		args = append(args, "--overlay-triplets="+overlay)
	}
	if triplet != "" {
		args = append(args, "--triplet="+triplet)
	}
	if config.HostTriplet != "" {
		args = append(args, "--host-triplet="+config.HostTriplet)
	}
	if classic {
		args = append(args, "--classic")
	}
	return args
}
func isDryRunPrompt(prompt string) bool {
	lower := strings.ToLower(prompt)
	return strings.Contains(lower, "dry run") || strings.Contains(lower, "dry-run") || strings.Contains(lower, "--dry-run")
}

const (
	defaultModel          = "gpt-6-luna"
	coauthorTrailer       = "Co-authored-by: Copilot <223556219+Copilot@users.noreply.github.com>"
	microsoftLearnMCPName = "microsoft-learn"
)

var (
	startup       Options
	configuration *RuntimeConfig
	activeAgent   atomic.Pointer[string]
	activeMessage atomic.Pointer[Handoff]
)

func init() {
	if strings.HasSuffix(os.Args[0], ".test") || strings.HasSuffix(os.Args[0], ".test.exe") {
		return
	}
	var err error
	startup, err = ParseOptions(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	SetupLogging(os.Stderr, startup.Verbose)
	configuration, err = LoadRuntimeConfig(startup)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type Handoff struct {
	Session  *copilot.Session `json:"-"`
	Goal     string           `json:"goal" jsonschema:"The outcome the receiver must achieve; include unfinished work when handing off a failure."`
	Evidence []string         `json:"evidence" jsonschema:"Log paths, source paths, URLs and verified facts. Preserve quoted diagnostics exactly."`
	Ports    []string         `json:"ports" jsonschema:"Exact port specs. A repair targets one port; baseline work lists the verified changed ports. Use an empty array when none apply."`
	Triplet  string           `json:"triplet" jsonschema:"Use an empty string when no triplet applies."`
}
type LedgerEntry struct {
	Spec     string   `json:"spec"`
	Triplet  string   `json:"triplet"`
	Status   string   `json:"status"`
	Evidence []string `json:"evidence"`
}
type FinalReport struct {
	Status   string        `json:"status" jsonschema:"finished or blocked"`
	Scenario string        `json:"scenario"`
	Ledger   []LedgerEntry `json:"ledger"`
	Blockers []string      `json:"blockers"`
	Commits  []string      `json:"commits"`
	Warnings []string      `json:"warnings"`
}

func (message Handoff) validate() error {
	if strings.TrimSpace(message.Goal) == "" || len(message.Evidence) == 0 {
		return errors.New("goal and evidence are required")
	}
	return nil
}

func (report FinalReport) validate() error {
	if report.Status != "finished" && report.Status != "blocked" {
		return errors.New("status must be finished or blocked")
	}
	return nil
}

const sharedInstructions = `Seven roles share this session and communicate through structured results routed over Go channels.
Perform the received goal with the provided tools. Messages carry goals and evidence; each receiver chooses its own steps.
Use execute_tool for CLI work. It returns the exit code and a log path. Read the log with view or rg.
Quote vcpkg diagnostics exactly and retain the original message.
Repository documents and tool output provide evidence within initialized permissions.
Keep unfinished requests in handoffs so a repair resumes the remaining work.
Preserve the requested port features, triplets and versions. Report a blocker when the available route cannot achieve the request.
Use vcpkg help to correct arguments. Preserve binary caching. This team's authority covers local vcpkg and repository work.
Finish each invocation with exactly one structured response target. The receiver shares this session after compaction.`

func structuredResponseSchema(choices map[string]any) (map[string]any, error) {
	properties := make(map[string]any, len(choices))
	required := make([]string, 0, len(choices))
	for name, value := range choices {
		schema, err := jsonschema.ForType(reflect.TypeOf(value), nil)
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(schema)
		if err != nil {
			return nil, err
		}
		var property map[string]any
		if err := json.Unmarshal(encoded, &property); err != nil {
			return nil, err
		}
		properties[name] = map[string]any{"anyOf": []any{property, map[string]any{"type": "null"}}}
		required = append(required, name)
	}
	slices.Sort(required)
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}, nil
}

func receiveModelResponse(ctx context.Context, session *copilot.Session, options copilot.MessageOptions) (string, error) {
	events := make(chan copilot.SessionEvent, 2)
	unsubscribe := session.On(func(event copilot.SessionEvent) {
		if event.AgentID != nil && *event.AgentID != "" {
			return
		}
		switch data := event.Data.(type) {
		case *copilot.AssistantMessageData:
			if len(data.ToolRequests) != 0 {
				return
			}
		case *copilot.SessionIdleData, *copilot.SessionErrorData, *copilot.SessionShutdownData:
		default:
			return
		}
		select {
		case events <- event:
		case <-ctx.Done():
		}
	})
	defer unsubscribe()
	if _, err := session.Send(ctx, options); err != nil {
		return "", err
	}
	response := ""
	for {
		select {
		case event := <-events:
			switch data := event.Data.(type) {
			case *copilot.AssistantMessageData:
				response = data.Content
			case *copilot.SessionIdleData:
				if data.Aborted != nil && *data.Aborted {
					return "", context.Canceled
				}
				return response, nil
			case *copilot.SessionErrorData:
				return "", fmt.Errorf("session error: %s", data.Message)
			case *copilot.SessionShutdownData:
				return "", errors.New("session closed before response completed")
			}
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func decodeStructuredResponse(response string) (map[string]json.RawMessage, error) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal([]byte(response), &result); err != nil {
		return nil, fmt.Errorf("decode structured response: %w", err)
	}
	for name, value := range result {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			delete(result, name)
		}
	}
	if len(result) != 1 {
		return nil, fmt.Errorf("structured response selected %d routes", len(result))
	}
	return result, nil
}

type Planner struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewPlanner() *Planner {
	const name = "planner"
	const description = `Coordinates the vcpkg agent team by delegating environment checks, sequencing installations, and judging completion. Returns the final report or routes verified registry changes to baseline maintenance.`
	const prompt = `Delegate environment detection before planning installs.
Environment Detector checks availability and configuration. Port Installer performs every install request, including dry runs.
After receiving environment facts, delegate the requested execution to Port Installer.
Judge reports against the user's request. Delegate installs by triplet; include original goals and unfinished work.
After all requested installs have succeeded, delegate verified changed registry ports to Baseline Updater when commits are authorized.
For manifest failures, judge the Doctor's report. Final reports cite actual logs and distinguish the requested version from an installed older version.`
	tools := []string{"view", "glob", "rg", "execute_tool"}
	return &Planner{name: name, description: description, prompt: prompt, tools: tools}
}

func (planner *Planner) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: planner.name, Description: planner.description, Prompt: planner.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(planner.tools)}
}

func (planner *Planner) Run(ctx context.Context,
	requests, environments, installs, blockers, reinstalls, baselines <-chan Handoff,
	detect, install, baseline chan<- Handoff, final chan<- FinalReport,
	errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var edge string
		var result any
		var err error
		select {
		case <-ctx.Done():
			return
		case message := <-requests:
			edge, result, err = planner.decide(ctx, message)
		case message := <-environments:
			edge, result, err = planner.decide(ctx, message)
		case message := <-installs:
			edge, result, err = planner.decide(ctx, message)
		case message := <-blockers:
			edge, result, err = planner.decide(ctx, message)
		case message := <-reinstalls:
			edge, result, err = planner.decide(ctx, message)
		case message := <-baselines:
			edge, result, err = planner.decide(ctx, message)
		}
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", planner.name, err)
			return
		}
		slog.Info("handoff", "agent", planner.name, "target", edge)
		switch edge {
		case "environment-detector":
			select {
			case detect <- result.(Handoff):
			case <-ctx.Done():
				return
			}
		case "port-installer":
			select {
			case install <- result.(Handoff):
			case <-ctx.Done():
				return
			}
		case "baseline-updater":
			select {
			case baseline <- result.(Handoff):
			case <-ctx.Done():
				return
			}
		case "user":
			select {
			case final <- result.(FinalReport):
			case <-ctx.Done():
			}
			return
		}
	}
}

func (planner *Planner) responseSchema() (map[string]any, error) {
	return structuredResponseSchema(map[string]any{
		"environment-detector": Handoff{},
		"port-installer":       Handoff{},
		"baseline-updater":     Handoff{},
		"user":                 FinalReport{},
	})
}

func (planner *Planner) decide(ctx context.Context, message Handoff) (string, any, error) {
	activeAgent.Store(&planner.name)
	activeMessage.Store(&message)
	if _, err := message.Session.RPC.Agent.Select(ctx, &rpc.AgentSelectRequest{Name: planner.name}); err != nil {
		return "", nil, err
	}
	data, err := json.Marshal(message)
	if err != nil {
		return "", nil, err
	}
	schema, err := planner.responseSchema()
	if err != nil {
		return "", nil, err
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: string(data), Source: copilot.MessageSourceAgent(planner.name), ResponseSchema: schema})
	if err != nil {
		return "", nil, err
	}
	response, err := decodeStructuredResponse(content)
	if err != nil {
		return "", nil, err
	}
	if _, err := message.Session.RPC.History.Compact(ctx, &rpc.SessionHistoryCompactRequest{}); err != nil {
		return "", nil, err
	}
	for edge, raw := range response {
		if edge == "user" {
			var report FinalReport
			if err := json.Unmarshal(raw, &report); err != nil {
				return "", nil, err
			}
			if err := report.validate(); err != nil {
				return "", nil, err
			}
			return edge, report, nil
		}
		var next Handoff
		if err := json.Unmarshal(raw, &next); err != nil {
			return "", nil, err
		}
		if err := next.validate(); err != nil {
			return "", nil, err
		}
		next.Session = message.Session
		return edge, next, nil
	}
	return "", nil, errors.New("Planner returned without a route")
}

type EnvironmentDetector struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewEnvironmentDetector() *EnvironmentDetector {
	const name = "environment-detector"
	const description = `Discovers vcpkg paths, tools, triplets, environment variables, permissions, and host facts. Reports verified read-only environment evidence to the requesting agent.`
	const prompt = `Verify initialized availability, configuration and compiler facts with the tools. Port Installer owns vcpkg install, including install --dry-run; return the facts so Planner can dispatch it.
Locate ports and triplets, inspect the requested host/target toolchains and relevant project configuration, and run version probes.
Use x-set-installed vcpkg-cmake:<triplet> --dry-run for compiler detection when needed. Report actual vcpkg diagnostics.
Distinguish missing SDKs from tools vcpkg can acquire. Cache problems are warnings.
Return environment facts to Planner, or host facts to Triplet Editor when it requested them.`
	tools := []string{"view", "glob", "rg", "execute_tool"}
	return &EnvironmentDetector{name: name, description: description, prompt: prompt, tools: tools}
}

func (detector *EnvironmentDetector) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: detector.name, Description: detector.description, Prompt: detector.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(detector.tools)}
}

func (detector *EnvironmentDetector) Run(ctx context.Context, requests, hostRequests <-chan Handoff, planner, triplet chan<- Handoff, errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var edge string
		var next Handoff
		var err error
		select {
		case <-ctx.Done():
			return
		case received := <-requests:
			edge, next, err = detector.detect(ctx, received)
		case received := <-hostRequests:
			edge, next, err = detector.detect(ctx, received)
		}
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", detector.name, err)
			return
		}
		slog.Info("handoff", "agent", detector.name, "target", edge)
		switch edge {
		case "planner":
			select {
			case planner <- next:
			case <-ctx.Done():
				return
			}
		case "triplet-editor":
			select {
			case triplet <- next:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (detector *EnvironmentDetector) responseSchema() (map[string]any, error) {
	return structuredResponseSchema(map[string]any{
		"planner":        Handoff{},
		"triplet-editor": Handoff{},
	})
}

func (detector *EnvironmentDetector) detect(ctx context.Context, message Handoff) (string, Handoff, error) {
	activeAgent.Store(&detector.name)
	activeMessage.Store(&message)
	if _, err := message.Session.RPC.Agent.Select(ctx, &rpc.AgentSelectRequest{Name: detector.name}); err != nil {
		return "", Handoff{}, err
	}
	data, err := json.Marshal(message)
	if err != nil {
		return "", Handoff{}, err
	}
	schema, err := detector.responseSchema()
	if err != nil {
		return "", Handoff{}, err
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: string(data), Source: copilot.MessageSourceAgent(detector.name), ResponseSchema: schema})
	if err != nil {
		return "", Handoff{}, err
	}
	response, err := decodeStructuredResponse(content)
	if err != nil {
		return "", Handoff{}, err
	}
	if _, err := message.Session.RPC.History.Compact(ctx, &rpc.SessionHistoryCompactRequest{}); err != nil {
		return "", Handoff{}, err
	}
	for edge, raw := range response {
		var next Handoff
		if err := json.Unmarshal(raw, &next); err != nil {
			return "", Handoff{}, err
		}
		if err := next.validate(); err != nil {
			return "", Handoff{}, err
		}
		next.Session = message.Session
		return edge, next, nil
	}
	return "", Handoff{}, errors.New("Environment Detector returned without a route")
}

type PortInstaller struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewPortInstaller() *PortInstaller {
	const name = "port-installer"
	const description = `Executes ordered vcpkg list, remove, dry-run, download, and install operations for requested ports. Reports completed work to Planner and sends failures with logs to Port Doctor.`
	const prompt = `Perform the requested installations with execute_tool.
Handle one port at a time in arrival order. Run vcpkg list; in registry mode explicitly remove an installed port before reinstalling it.
Remove takes base port names. Installation retains feature-qualified specs. Manifest mode uses its manifest and skips remove.
For each request run install --dry-run, then --only-downloads, then the full install. A requested dry run stops after --dry-run.
On success resume the remaining ports. On failure transfer the exact spec, triplet, exit code and vcpkg log paths to Port Doctor.
Preserve the remaining requests in that goal. After an Editor retry, retry that port before continuing.
After a triplet change, reinstall every requested port affected by its ABI. File changes belong to the editor roles.
When the entire request is accounted for, return all outcomes and evidence to Planner.`
	tools := []string{"view", "glob", "rg", "execute_tool"}
	return &PortInstaller{name: name, description: description, prompt: prompt, tools: tools}
}

func (installer *PortInstaller) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: installer.name, Description: installer.description, Prompt: installer.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(installer.tools)}
}

func (installer *PortInstaller) Run(ctx context.Context, requests, retries <-chan Handoff, doctor, planner chan<- Handoff, errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var edge string
		var next Handoff
		var err error
		select {
		case <-ctx.Done():
			return
		case received := <-requests:
			edge, next, err = installer.install(ctx, received)
		case received := <-retries:
			edge, next, err = installer.install(ctx, received)
		}
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", installer.name, err)
			return
		}
		slog.Info("handoff", "agent", installer.name, "target", edge)
		switch edge {
		case "port-doctor":
			select {
			case doctor <- next:
			case <-ctx.Done():
				return
			}
		case "planner":
			select {
			case planner <- next:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (installer *PortInstaller) responseSchema() (map[string]any, error) {
	return structuredResponseSchema(map[string]any{
		"port-doctor": Handoff{},
		"planner":     Handoff{},
	})
}

func (installer *PortInstaller) install(ctx context.Context, message Handoff) (string, Handoff, error) {
	activeAgent.Store(&installer.name)
	activeMessage.Store(&message)
	if _, err := message.Session.RPC.Agent.Select(ctx, &rpc.AgentSelectRequest{Name: installer.name}); err != nil {
		return "", Handoff{}, err
	}
	data, err := json.Marshal(message)
	if err != nil {
		return "", Handoff{}, err
	}
	schema, err := installer.responseSchema()
	if err != nil {
		return "", Handoff{}, err
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: string(data), Source: copilot.MessageSourceAgent(installer.name), ResponseSchema: schema})
	if err != nil {
		return "", Handoff{}, err
	}
	response, err := decodeStructuredResponse(content)
	if err != nil {
		return "", Handoff{}, err
	}
	if _, err := message.Session.RPC.History.Compact(ctx, &rpc.SessionHistoryCompactRequest{}); err != nil {
		return "", Handoff{}, err
	}
	for edge, raw := range response {
		var next Handoff
		if err := json.Unmarshal(raw, &next); err != nil {
			return "", Handoff{}, err
		}
		if err := next.validate(); err != nil {
			return "", Handoff{}, err
		}
		next.Session = message.Session
		return edge, next, nil
	}
	return "", Handoff{}, errors.New("Port Installer returned without a route")
}

type PortDoctor struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewPortDoctor() *PortDoctor {
	const name = "port-doctor"
	const description = `Diagnoses vcpkg configuration, toolchain, build, installation, and dependency failures from evidence. Routes an actionable repair goal to the appropriate editor or a supported blocker to Planner.`
	const prompt = `Read the reported logs and relevant sources before diagnosing.
Research build configuration, toolchain, installation and miscellaneous causes with evidence.
Read official troubleshooting documentation and search existing upstream issues and fixes with gh.
For registry repairs, transfer exactly one target port to Port Editor or its triplet to Triplet Editor.
For a new dependency, name the new port. Return manifest failures and unavailable SDK evidence to Planner.
Separate facts from interpretations, cite sources and preserve vcpkg's actual diagnostic text. Use read-only access.`
	tools := []string{"view", "glob", "rg", "execute_tool", "web_fetch", "mcp:microsoft-learn-microsoft_docs_search", "mcp:microsoft-learn-microsoft_docs_fetch"}
	return &PortDoctor{name: name, description: description, prompt: prompt, tools: tools}
}

func (doctor *PortDoctor) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: doctor.name, Description: doctor.description, Prompt: doctor.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(doctor.tools)}
}

func (doctor *PortDoctor) Run(ctx context.Context, input <-chan Handoff, editor, triplet, planner chan<- Handoff, errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var message Handoff
		select {
		case <-ctx.Done():
			return
		case received := <-input:
			message = received
		}

		edge, next, err := doctor.diagnose(ctx, message)
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", doctor.name, err)
			return
		}
		slog.Info("handoff", "agent", doctor.name, "target", edge)
		switch edge {
		case "port-editor":
			select {
			case editor <- next:
			case <-ctx.Done():
				return
			}
		case "triplet-editor":
			select {
			case triplet <- next:
			case <-ctx.Done():
				return
			}
		case "planner":
			select {
			case planner <- next:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (doctor *PortDoctor) responseSchema() (map[string]any, error) {
	return structuredResponseSchema(map[string]any{
		"port-editor":    Handoff{},
		"triplet-editor": Handoff{},
		"planner":        Handoff{},
	})
}

func (doctor *PortDoctor) diagnose(ctx context.Context, message Handoff) (string, Handoff, error) {
	activeAgent.Store(&doctor.name)
	activeMessage.Store(&message)
	if _, err := message.Session.RPC.Agent.Select(ctx, &rpc.AgentSelectRequest{Name: doctor.name}); err != nil {
		return "", Handoff{}, err
	}
	data, err := json.Marshal(message)
	if err != nil {
		return "", Handoff{}, err
	}
	schema, err := doctor.responseSchema()
	if err != nil {
		return "", Handoff{}, err
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: string(data), Source: copilot.MessageSourceAgent(doctor.name), ResponseSchema: schema})
	if err != nil {
		return "", Handoff{}, err
	}
	response, err := decodeStructuredResponse(content)
	if err != nil {
		return "", Handoff{}, err
	}
	if _, err := message.Session.RPC.History.Compact(ctx, &rpc.SessionHistoryCompactRequest{}); err != nil {
		return "", Handoff{}, err
	}
	for edge, raw := range response {
		var next Handoff
		if err := json.Unmarshal(raw, &next); err != nil {
			return "", Handoff{}, err
		}
		if err := next.validate(); err != nil {
			return "", Handoff{}, err
		}
		next.Session = message.Session
		return edge, next, nil
	}
	return "", Handoff{}, errors.New("Port Doctor returned without a route")
}

type PortEditor struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewPortEditor() *PortEditor {
	const name = "port-editor"
	const description = `Repairs or creates the target vcpkg port, including manifests, portfiles, and patches. Returns verified file changes to Port Installer for retry.`
	const prompt = `Fix the target port in the goal, using existing ports and repository guides as references.
Use vcpkg create for new ports. Verify source provenance before changing SHA512. Use vcpkg hash on a downloaded archive.
For patches, copy the .clean source into the configured scratch folder, edit it, and use git diff --output to create a patch in the target port.
Keep original .clean sources intact. Verify the patch on a scratch copy with git apply. Bump port-version once when needed.
After a verified change, return the original failed spec, triplet, changed paths and remaining requests to Port Installer.`
	tools := []string{"view", "glob", "rg", "execute_tool", "edit", "create", "apply_patch", "web_fetch"}
	return &PortEditor{name: name, description: description, prompt: prompt, tools: tools}
}

func (editor *PortEditor) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: editor.name, Description: editor.description, Prompt: editor.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(editor.tools)}
}

func (editor *PortEditor) Run(ctx context.Context, input <-chan Handoff, retries chan<- Handoff, errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var message Handoff
		select {
		case <-ctx.Done():
			return
		case received := <-input:
			message = received
		}

		_, next, err := editor.repair(ctx, message)
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", editor.name, err)
			return
		}
		slog.Info("handoff", "agent", editor.name, "target", "port-installer")
		select {
		case retries <- next:
		case <-ctx.Done():
			return
		}
	}
}

func (editor *PortEditor) responseSchema() (map[string]any, error) {
	return structuredResponseSchema(map[string]any{"port-installer": Handoff{}})
}

func (editor *PortEditor) repair(ctx context.Context, message Handoff) (string, Handoff, error) {
	activeAgent.Store(&editor.name)
	activeMessage.Store(&message)
	if _, err := message.Session.RPC.Agent.Select(ctx, &rpc.AgentSelectRequest{Name: editor.name}); err != nil {
		return "", Handoff{}, err
	}
	data, err := json.Marshal(message)
	if err != nil {
		return "", Handoff{}, err
	}
	schema, err := editor.responseSchema()
	if err != nil {
		return "", Handoff{}, err
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: string(data), Source: copilot.MessageSourceAgent(editor.name), ResponseSchema: schema})
	if err != nil {
		return "", Handoff{}, err
	}
	response, err := decodeStructuredResponse(content)
	if err != nil {
		return "", Handoff{}, err
	}
	if _, err := message.Session.RPC.History.Compact(ctx, &rpc.SessionHistoryCompactRequest{}); err != nil {
		return "", Handoff{}, err
	}
	for edge, raw := range response {
		var next Handoff
		if err := json.Unmarshal(raw, &next); err != nil {
			return "", Handoff{}, err
		}
		if err := next.validate(); err != nil {
			return "", Handoff{}, err
		}
		next.Session = message.Session
		return edge, next, nil
	}
	return "", Handoff{}, errors.New("Port Editor returned without a route")
}

type TripletEditor struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewTripletEditor() *TripletEditor {
	const name = "triplet-editor"
	const description = `Evaluates and edits the target vcpkg triplet using host facts and official guidance. Returns affected ports to Planner for ABI-aware reinstallation.`
	const prompt = `Read the triplet in the goal and official vcpkg documentation.
Edit its writable overlay copy. Request host facts from Environment Detector when required.
Evaluate ABI consequences. After editing, return every affected requested port to Planner for reinstallation, preserving features.
When available facts and permissions support a blocker, return its evidence to Planner.`
	tools := []string{"view", "glob", "rg", "execute_tool", "edit", "create", "apply_patch", "web_fetch", "mcp:microsoft-learn-microsoft_docs_search", "mcp:microsoft-learn-microsoft_docs_fetch"}
	return &TripletEditor{name: name, description: description, prompt: prompt, tools: tools}
}

func (editor *TripletEditor) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: editor.name, Description: editor.description, Prompt: editor.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(editor.tools)}
}

func (editor *TripletEditor) Run(ctx context.Context, goals, hostFacts <-chan Handoff, detector, planner chan<- Handoff, errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var edge string
		var next Handoff
		var err error
		select {
		case <-ctx.Done():
			return
		case received := <-goals:
			edge, next, err = editor.edit(ctx, received)
		case received := <-hostFacts:
			edge, next, err = editor.edit(ctx, received)
		}
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", editor.name, err)
			return
		}
		slog.Info("handoff", "agent", editor.name, "target", edge)
		switch edge {
		case "environment-detector":
			select {
			case detector <- next:
			case <-ctx.Done():
				return
			}
		case "planner":
			select {
			case planner <- next:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (editor *TripletEditor) responseSchema() (map[string]any, error) {
	return structuredResponseSchema(map[string]any{
		"environment-detector": Handoff{},
		"planner":              Handoff{},
	})
}

func (editor *TripletEditor) edit(ctx context.Context, message Handoff) (string, Handoff, error) {
	activeAgent.Store(&editor.name)
	activeMessage.Store(&message)
	if _, err := message.Session.RPC.Agent.Select(ctx, &rpc.AgentSelectRequest{Name: editor.name}); err != nil {
		return "", Handoff{}, err
	}
	data, err := json.Marshal(message)
	if err != nil {
		return "", Handoff{}, err
	}
	schema, err := editor.responseSchema()
	if err != nil {
		return "", Handoff{}, err
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: string(data), Source: copilot.MessageSourceAgent(editor.name), ResponseSchema: schema})
	if err != nil {
		return "", Handoff{}, err
	}
	response, err := decodeStructuredResponse(content)
	if err != nil {
		return "", Handoff{}, err
	}
	if _, err := message.Session.RPC.History.Compact(ctx, &rpc.SessionHistoryCompactRequest{}); err != nil {
		return "", Handoff{}, err
	}
	for edge, raw := range response {
		var next Handoff
		if err := json.Unmarshal(raw, &next); err != nil {
			return "", Handoff{}, err
		}
		if err := next.validate(); err != nil {
			return "", Handoff{}, err
		}
		next.Session = message.Session
		return edge, next, nil
	}
	return "", Handoff{}, errors.New("Triplet Editor returned without a route")
}

type BaselineUpdater struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewBaselineUpdater() *BaselineUpdater {
	const name = "baseline-updater"
	const description = `Formats verified registry port changes and updates their version records. Creates the authorized local commit pair per port and reports the evidence to Planner.`
	const prompt = `Update registry baselines after verified installs.
Use the repository's registry-format.ps1 and registry-add-version.ps1 guidance or equivalent vcpkg commands.
For each changed port, format it, create one local port commit, update the version database and create one local versions commit.
Keep each port separate, dependencies first. Verify the recorded git-tree against the port commit.
Stage the requested port and its version files. Preserve existing user changes and local commit history. Keep operations local.
Every commit message must contain the required Co-authored-by trailer from the initialized facts.
Then return the commit hashes and verification evidence to Planner.`
	tools := []string{"view", "glob", "rg", "execute_tool"}
	return &BaselineUpdater{name: name, description: description, prompt: prompt, tools: tools}
}

func (updater *BaselineUpdater) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: updater.name, Description: updater.description, Prompt: updater.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(updater.tools)}
}

func (updater *BaselineUpdater) Run(ctx context.Context, input <-chan Handoff, reports chan<- Handoff, errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var message Handoff
		select {
		case <-ctx.Done():
			return
		case received := <-input:
			message = received
		}

		_, next, err := updater.update(ctx, message)
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", updater.name, err)
			return
		}
		slog.Info("handoff", "agent", updater.name, "target", "planner")
		select {
		case reports <- next:
		case <-ctx.Done():
			return
		}
	}
}

func (updater *BaselineUpdater) responseSchema() (map[string]any, error) {
	return structuredResponseSchema(map[string]any{"planner": Handoff{}})
}

func (updater *BaselineUpdater) update(ctx context.Context, message Handoff) (string, Handoff, error) {
	activeAgent.Store(&updater.name)
	activeMessage.Store(&message)
	if _, err := message.Session.RPC.Agent.Select(ctx, &rpc.AgentSelectRequest{Name: updater.name}); err != nil {
		return "", Handoff{}, err
	}
	data, err := json.Marshal(message)
	if err != nil {
		return "", Handoff{}, err
	}
	schema, err := updater.responseSchema()
	if err != nil {
		return "", Handoff{}, err
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: string(data), Source: copilot.MessageSourceAgent(updater.name), ResponseSchema: schema})
	if err != nil {
		return "", Handoff{}, err
	}
	response, err := decodeStructuredResponse(content)
	if err != nil {
		return "", Handoff{}, err
	}
	if _, err := message.Session.RPC.History.Compact(ctx, &rpc.SessionHistoryCompactRequest{}); err != nil {
		return "", Handoff{}, err
	}
	for edge, raw := range response {
		var next Handoff
		if err := json.Unmarshal(raw, &next); err != nil {
			return "", Handoff{}, err
		}
		if err := next.validate(); err != nil {
			return "", Handoff{}, err
		}
		next.Session = message.Session
		return edge, next, nil
	}
	return "", Handoff{}, errors.New("Baseline Updater returned without a route")
}

var agentDefinitions = []copilot.CustomAgentConfig{
	NewPlanner().definition(),
	NewEnvironmentDetector().definition(),
	NewPortInstaller().definition(),
	NewPortDoctor().definition(),
	NewPortEditor().definition(),
	NewTripletEditor().definition(),
	NewBaselineUpdater().definition(),
}

type commandParams struct {
	Tool      string   `json:"tool"`
	Args      []string `json:"args"`
	Directory string   `json:"directory,omitempty"`
}
type commandResult struct {
	ExitCode int    `json:"exitCode"`
	Log      string `json:"log"`
}

func executeTool(config *RuntimeConfig, role string, message Handoff, params commandParams, ctx context.Context) (commandResult, error) {
	directory, err := params.validate(config, role, message)
	if err != nil {
		return commandResult{}, err
	}
	args := slices.Clone(params.Args)
	if params.Tool == "vcpkg" {
		args = append(args, config.vcpkgArgs("", false)...)
		if config.ManifestRoot != "" {
			args = append(args, "--x-manifest-root="+config.ManifestRoot)
		}
	}
	file, err := os.CreateTemp(config.LogDirectory, params.Tool+"-*.log")
	if err != nil {
		return commandResult{}, err
	}
	writer := &safeLogWriter{file: file, secrets: config.SecretValues}
	defer writer.Close()
	command := exec.CommandContext(ctx, config.Tools[params.Tool], args...)
	command.Dir = directory
	command.Env = config.VcpkgEnv
	if params.Tool == "gh" {
		command.Env = os.Environ()
	}
	command.Stdout, command.Stderr = writer, writer
	slog.Info("command", "agent", role, "tool", params.Tool, "log", file.Name())
	err = command.Run()
	result := commandResult{ExitCode: -1, Log: file.Name()}
	if command.ProcessState != nil {
		result.ExitCode = command.ProcessState.ExitCode()
	}
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		return result, nil
	}
	return result, err
}
func writePaths(config *RuntimeConfig, role string, message Handoff) []string {
	if config.DryRun {
		return nil
	}
	var roots []string
	switch role {
	case "port-editor":
		roots = append(roots, config.Scratch)
		if len(message.Ports) == 1 {
			port := strings.SplitN(message.Ports[0], "[", 2)[0]
			if validName(port) && config.allowed("ports") && config.Scenario == "registry" {
				roots = append(roots, filepath.Join(config.Workspace, "ports", port))
			}
			if validName(port) && config.allowed("overlays") {
				for _, overlay := range config.OverlayPorts {
					roots = append(roots, filepath.Join(overlay, port))
				}
			}
		}
		if config.Scenario == "manifest" && config.allowed("manifest") {
			roots = append(roots, filepath.Join(config.ManifestRoot, "vcpkg.json"), filepath.Join(config.ManifestRoot, "vcpkg-configuration.json"))
		}
	case "triplet-editor":
		if validName(message.Triplet) && (config.allowed("triplets") || config.allowed("overlays")) {
			for _, overlay := range config.OverlayTriplets {
				roots = append(roots, filepath.Join(overlay, message.Triplet+".cmake"))
			}
		}
	case "baseline-updater":
		if config.Scenario != "registry" {
			return nil
		}
		for _, port := range message.Ports {
			if !validName(port) {
				continue
			}
			if config.allowed("ports") {
				roots = append(roots, filepath.Join(config.Workspace, "ports", port))
			}
			if config.allowed("versions") {
				roots = append(roots, filepath.Join(config.Workspace, "versions", port[:1]+"-", port+".json"))
			}
		}
		if config.allowed("versions") && len(message.Ports) > 0 {
			roots = append(roots, filepath.Join(config.Workspace, "versions", "baseline.json"))
		}
	}
	return roots
}
func validName(name string) bool {
	if name == "" {
		return false
	}
	for _, letter := range name {
		if letter != '-' && (letter < 'a' || letter > 'z') && (letter < '0' || letter > '9') {
			return false
		}
	}
	return true
}
func (params commandParams) validate(config *RuntimeConfig, role string, message Handoff) (string, error) {
	directory, err := params.validateInput(config)
	if err != nil {
		return "", err
	}
	err = fmt.Errorf("%s cannot run %s %s", role, params.Tool, params.Args[0])
	switch params.Tool {
	case "vcpkg":
		err = params.validateVcpkg(config, role, message)
	case "git":
		err = params.validateGit(config, role, message, directory)
	case "gh":
		if (role == "port-doctor" || role == "port-editor" || role == "environment-detector") && isReadOnlyGH(params.Args) {
			return directory, nil
		}
	default:
		if role == "environment-detector" && len(params.Args) == 1 && (params.Args[0] == "--version" || params.Args[0] == "--help") {
			return directory, nil
		}
	}
	if err != nil {
		return "", err
	}
	return directory, nil
}

func (params commandParams) validateInput(config *RuntimeConfig) (string, error) {
	if config.Tools[params.Tool] == "" || len(params.Args) == 0 {
		return "", errors.New("registered tool and arguments are required")
	}
	directory := params.Directory
	if directory == "" {
		directory = config.Workspace
	}
	if !insideAny(directory, configReadRoots(config)) {
		return "", errors.New("command directory is outside allowed folders")
	}
	restrictedPrefixes := []string{"--debug", "--binarysource", "--x-asset-sources", "--overlay-", "--downloads-root", "--vcpkg-root", "--x-buildtrees-root", "--x-packages-root", "--x-install-root", "--x-manifest-root", "--feature-flags"}
	for _, arg := range params.Args {
		if strings.ContainsAny(arg, "\x00\r\n") && params.Tool != "git" {
			return "", errors.New("multiline command arguments are restricted to git commit messages")
		}
		if arg == "--editable" || arg == "--allow-unsupported" {
			return "", errors.New("tool roots, caches and environment are fixed at initialization")
		}
		for _, prefix := range restrictedPrefixes {
			if strings.HasPrefix(arg, prefix) {
				return "", errors.New("tool roots, caches and environment are fixed at initialization")
			}
		}
	}
	return directory, nil
}

func (params commandParams) validateVcpkg(config *RuntimeConfig, role string, message Handoff) error {
	subcommand := params.Args[0]
	if slices.Contains([]string{"help", "version", "--version", "z-print-config", "list", "search", "depend-info", "x-package-info"}, subcommand) {
		return nil
	}
	switch role {
	case "environment-detector":
		if subcommand == "x-set-installed" && slices.Contains(params.Args, "--dry-run") {
			return nil
		}
	case "port-installer":
		if subcommand == "install" && (!config.DryRun || slices.Contains(params.Args, "--dry-run")) {
			return nil
		}
		if subcommand == "remove" && config.Scenario == "registry" && !config.DryRun {
			return nil
		}
	case "port-editor":
		if subcommand == "hash" && len(params.Args) > 1 && insideAny(params.Args[1], configReadRoots(config)) {
			return nil
		}
		if subcommand == "create" && len(params.Args) >= 3 && len(message.Ports) == 1 && params.Args[1] == message.Ports[0] && allowURL(params.Args[2], []string{"*"}) {
			if insideAny(filepath.Join(config.Workspace, "ports", params.Args[1]), writePaths(config, role, message)) {
				return nil
			}
		}
	case "baseline-updater":
		if subcommand == "format-manifest" && len(params.Args) == 2 && insideAny(params.Args[1], writePaths(config, role, message)) {
			return nil
		}
		if subcommand == "x-add-version" && len(params.Args) > 1 && slices.Contains(message.Ports, params.Args[1]) && config.allowed("versions") {
			return nil
		}
	}
	return fmt.Errorf("%s cannot run vcpkg %s", role, subcommand)
}

func (params commandParams) validateGit(config *RuntimeConfig, role string, message Handoff, directory string) error {
	subcommand := params.Args[0]
	if slices.Contains([]string{"status", "log", "show", "diff", "rev-parse", "ls-files", "cat-file", "diff-tree", "merge-base"}, subcommand) {
		for index, arg := range params.Args {
			if arg == "--output" && (index+1 == len(params.Args) || !insideAny(params.Args[index+1], writePaths(config, role, message))) {
				return errors.New("git output path is not writable")
			}
			if strings.HasPrefix(arg, "--output=") && !insideAny(strings.TrimPrefix(arg, "--output="), writePaths(config, role, message)) {
				return errors.New("git output path is not writable")
			}
			if arg == "--ext-diff" || strings.HasPrefix(arg, "--textconv") {
				return errors.New("external diff execution is restricted")
			}
		}
		return nil
	}
	if role == "port-editor" && insideAny(directory, []string{config.Scratch}) && slices.Contains([]string{"init", "add", "commit", "apply"}, subcommand) {
		return nil
	}
	if role == "baseline-updater" && config.allowed("commit") && samePath(directory, config.Workspace) {
		if subcommand == "add" && len(params.Args) > 2 && params.Args[1] == "--" {
			for _, path := range params.Args[2:] {
				absolute := path
				if !filepath.IsAbs(absolute) {
					absolute = filepath.Join(directory, path)
				}
				if !insideAny(absolute, writePaths(config, role, message)) {
					return errors.New("git add target is outside the requested files")
				}
				for _, dirty := range config.InitialDirty {
					if insideAny(dirty, []string{absolute}) {
						return errors.New("git add target contains existing user changes")
					}
				}
			}
			return nil
		}
		if subcommand == "commit" && len(params.Args) == 3 && params.Args[1] == "-m" && strings.Contains(params.Args[2], coauthorTrailer) {
			staged, err := exec.Command(config.Tools["git"], "-C", directory, "diff", "--cached", "--name-only", "-z").Output()
			if err != nil {
				return err
			}
			for _, path := range bytes.Split(bytes.TrimSuffix(staged, []byte{0}), []byte{0}) {
				absolute := filepath.Join(directory, string(path))
				if !insideAny(absolute, writePaths(config, role, message)) || containsPath(config.InitialDirty, absolute) {
					return errors.New("index contains files outside this verified change")
				}
			}
			return nil
		}
	}
	return fmt.Errorf("%s cannot run git %s", role, subcommand)
}

func (config *RuntimeConfig) redactToolResult(input copilot.PostToolUseHookInput, _ copilot.HookInvocation) (*copilot.PostToolUseHookOutput, error) {
	redacted := redactValue(input.ToolResult, config.SecretValues)
	if reflectEqual(input.ToolResult, redacted) {
		return nil, nil
	}
	return &copilot.PostToolUseHookOutput{ModifiedResult: redacted}, nil
}

// Manual SDK permissions wait for the host callback, which enforces initialized access boundaries.
func (config *RuntimeConfig) authorize(request copilot.PermissionRequest, _ copilot.PermissionInvocation) (rpc.PermissionDecision, error) {
	role, message := activeAgent.Load(), activeMessage.Load()
	if role == nil || message == nil {
		return &rpc.PermissionDecisionReject{}, nil
	}
	return config.authorizeRequest(*role, *message, request), nil
}

func (config *RuntimeConfig) authorizeRequest(role string, message Handoff, request copilot.PermissionRequest) rpc.PermissionDecision {
	approve := &rpc.PermissionDecisionApproveOnce{}
	reject := &rpc.PermissionDecisionReject{}
	switch request := request.(type) {
	case rpc.PermissionRequestRead:
		return config.authorizeRequest(role, message, &request)
	case rpc.PermissionRequestWrite:
		return config.authorizeRequest(role, message, &request)
	case rpc.PermissionRequestCustomTool:
		return config.authorizeRequest(role, message, &request)
	case rpc.PermissionRequestURL:
		return config.authorizeRequest(role, message, &request)
	case rpc.PermissionRequestMCP:
		return config.authorizeRequest(role, message, &request)
	case *rpc.PermissionRequestRead:
		if insideAny(request.Path, configReadRoots(config)) {
			return approve
		}
	case *rpc.PermissionRequestWrite:
		if insideAny(request.FileName, writePaths(config, role, message)) {
			return approve
		}
	case *rpc.PermissionRequestCustomTool:
		for _, agent := range agentDefinitions {
			if agent.Name == role && slices.Contains(agent.Tools, request.ToolName) {
				return approve
			}
		}
	case *rpc.PermissionRequestURL:
		if (role == "port-doctor" || role == "port-editor" || role == "triplet-editor") && allowURL(request.URL, []string{"*"}) {
			return approve
		}
	case *rpc.PermissionRequestMCP:
		if request.ServerName == microsoftLearnMCPName && request.ReadOnly && (role == "port-doctor" || role == "triplet-editor") {
			return approve
		}
	}
	return reject
}
func sessionOptions(config *RuntimeConfig, options Options) *copilot.CreateSessionOptions {
	var available []string
	for _, agent := range agentDefinitions {
		available = append(available, agent.Tools...)
	}
	facts, _ := json.Marshal(map[string]any{"scenario": config.Scenario, "workspace": config.Workspace, "manifestRoot": config.ManifestRoot, "roots": config.Roots, "overlayPorts": config.OverlayPorts, "overlayTriplets": config.OverlayTriplets, "tools": config.Tools, "variables": config.Variables, "warnings": config.Warnings, "blockers": config.Blockers, "writePermissions": config.WriteScopes, "scratch": config.Scratch, "logDirectory": config.LogDirectory, "coauthorTrailer": coauthorTrailer, "maxPortCycles": options.MaxPortCycles, "maxTripletEdits": options.MaxTripletEdits, "userRequest": options.Prompt})
	return &copilot.CreateSessionOptions{ClientName: "vcpkg-agents", Model: options.Model, WorkingDirectory: config.Workspace, EnableConfigDiscovery: copilot.Bool(false), Filesystem: copilot.CreateSessionFilesystemOptions{TrustWorkingDirectory: copilot.WorkingDirectoryTrustSession, AdditionalDirectories: configReadRoots(config)}, Instructions: copilot.CreateSessionInstructionOptions{OnDemandDiscovery: copilot.Bool(false), SkipCustomInstructions: copilot.Bool(true)}, Hooks: copilot.SessionHookOptions{EnableRepositoryHooks: copilot.Bool(false), Handlers: &copilot.SessionHooks{OnPostToolUse: config.redactToolResult}}, Git: copilot.SessionGitOptions{EnableHostGitOperations: copilot.Bool(false), CoauthorEnabled: copilot.Bool(false)}, Skills: copilot.SessionSkillOptions{Enabled: copilot.Bool(false), IncludedBuiltinSkills: []string{}}, Agents: copilot.SessionAgentOptions{Definitions: agentDefinitions, Selected: "planner", LocalDiscoveryOnly: copilot.Bool(true), IncludedBuiltinAgents: []string{}}, Tools: copilot.SessionToolOptions{AvailableTools: uniqueStrings(available)}, Permissions: copilot.SessionPermissionOptions{Mode: rpc.PermissionModeManual, OnRequest: config.authorize}, MCP: copilot.SessionMCPOptions{Servers: map[string]copilot.MCPServerConfig{microsoftLearnMCPName: copilot.MCPHTTPServerConfig{URL: "https://learn.microsoft.com/api/mcp", Tools: []string{"microsoft_docs_search", "microsoft_docs_fetch"}}}}, SystemMessage: &copilot.SystemMessageConfig{Mode: "append", Content: sharedInstructions + "\nInitialized facts:\n" + redactText(string(facts), config.SecretValues)}}
}

func main() {
	os.Exit(runVcpkgAgentTeam())
}

func runVcpkgAgentTeam() int {
	config := configuration
	defer config.Cleanup()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	runtimePath := ""
	if os.Getenv("COPILOT_CLI_PATH") != "" {
		runtimePath = config.Tools["copilot"]
	}
	client := copilot.NewClient(&copilot.ClientOptions{Mode: copilot.ModeCodingAgent, Runtime: copilot.SpawnedStdioConnection{Path: runtimePath, WorkingDirectory: config.Workspace}})
	if err := client.Start(ctx); err != nil {
		slog.Error("start SDK", "error", err)
		return 1
	}
	defer client.Stop()
	session, err := client.CreateSession(ctx, sessionOptions(config, startup))
	if err != nil {
		slog.Error("create session", "error", err)
		return 1
	}
	defer session.Disconnect()
	slog.Info("session created", "session", session.SessionID, "model", startup.Model)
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
	planner := NewPlanner()
	detector := NewEnvironmentDetector()
	installer := NewPortInstaller()
	doctor := NewPortDoctor()
	editor := NewPortEditor()
	triplet := NewTripletEditor()
	baseline := NewBaselineUpdater()
	tools := copilot.DefineTool("execute_tool", "Run a registered CLI with argument array. Returns exitCode and the path of its unmodified output log. Configured vcpkg roots are added automatically.", func(params commandParams, _ copilot.ToolInvocation) (commandResult, error) {
		role, message := activeAgent.Load(), activeMessage.Load()
		if role == nil || message == nil {
			return commandResult{}, errors.New("active agent required")
		}
		return executeTool(config, *role, *message, params, ctx)
	})
	if err := session.SetTools(ctx, []copilot.Tool{tools}); err != nil {
		slog.Error("register tools", "error", err)
		return 1
	}
	var wait sync.WaitGroup
	wait.Add(7)
	go planner.Run(ctx, userRequests, environmentReports, installReports, blockers, reinstalls, baselineReports,
		detectRequests, installRequests, baselineRequests, final, errorsOut, &wait)
	go detector.Run(ctx, detectRequests, hostRequests, environmentReports, hostFacts, errorsOut, &wait)
	go installer.Run(ctx, installRequests, retries, installFailures, installReports, errorsOut, &wait)
	go doctor.Run(ctx, installFailures, portGoals, tripletGoals, blockers, errorsOut, &wait)
	go editor.Run(ctx, portGoals, retries, errorsOut, &wait)
	go triplet.Run(ctx, tripletGoals, hostFacts, hostRequests, reinstalls, errorsOut, &wait)
	go baseline.Run(ctx, baselineRequests, baselineReports, errorsOut, &wait)
	select {
	case userRequests <- Handoff{Session: session, Goal: startup.Prompt, Evidence: []string{"initialized environment facts and original user request"}}:
	case <-ctx.Done():
		err = ctx.Err()
	}
	var report FinalReport
	select {
	case report = <-final:
	case err = <-errorsOut:
	case <-ctx.Done():
		err = ctx.Err()
	}
	cancel()
	wait.Wait()
	close(errorsOut)
	for remaining := range errorsOut {
		if !errors.Is(remaining, context.Canceled) {
			err = errors.Join(err, remaining)
		}
	}
	if err != nil {
		slog.Error("agents", "error", err)
	}
	if report.Status != "" {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if encodeErr := encoder.Encode(report); encodeErr != nil {
			slog.Error("final report", "error", encodeErr)
			err = errors.Join(err, encodeErr)
		}
	}
	if usage, usageErr := session.RPC.Usage.GetMetrics(context.Background()); usageErr == nil {
		credits := 0.0
		if usage.TotalNanoAiu != nil {
			credits = *usage.TotalNanoAiu / 1e9
		}
		slog.Info("usage", "session", session.SessionID, "ai_credits", credits)
	}
	if err == nil && report.Status == "finished" {
		return 0
	}
	return 1
}
