// The generated embed is the fallback runtime; the agents never receive its path.
//go:generate go tool bundler

package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	copilot "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/microsoft/copilot-sdk/go/v2/rpc"
	"io"
	"log/slog"
	"net/http"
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
	fs.StringVar(&options.Prompt, "prompt", "", "brief instruction describing the requested outcome (required)")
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
	fs.Var(&writes, "write", "write scope: none or ports,triplets,versions,manifest,overlays,create-overlays,commit; repeatable")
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
	allowedWriteScopes := map[string]bool{"none": true, "ports": true, "triplets": true, "versions": true, "manifest": true, "overlays": true, "create-overlays": true, "commit": true}
	for _, scope := range options.Write {
		if !allowedWriteScopes[scope] {
			return Options{}, fmt.Errorf("unknown --write scope %q", scope)
		}
		if slices.Contains(options.Write, "none") && len(options.Write) != 1 {
			return Options{}, errors.New("--write none cannot be combined with other write scopes")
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
	Variables        []VariableStatus
	Warnings         []string
	Blockers         []string
	VcpkgEnv         VcpkgEnvironment
	InitialDirty     []string
	LogDirectory     string
	WriteScopes      map[string]bool
}

type RuntimeConfigBuilder struct {
	options Options
	config  RuntimeConfig
}

func NewRuntimeConfigBuilder(options Options) *RuntimeConfigBuilder {
	return &RuntimeConfigBuilder{options: options}
}

func (builder *RuntimeConfigBuilder) Build() (*RuntimeConfig, error) {
	if err := builder.discoverPaths(); err != nil {
		return nil, err
	}
	if err := builder.resolveManifestAndTools(); err != nil {
		return nil, err
	}
	builder.loadVcpkgState()
	if err := builder.resolveLogDirectory(); err != nil {
		return nil, err
	}
	if err := builder.resolveScenarioAndOverlays(); err != nil {
		return nil, err
	}
	builder.resolveEnvironmentDiagnostics()
	builder.resolveWriteScopes()
	builder.resolvePreconditions()
	if fileExists(filepath.Join(builder.config.Workspace, ".git")) || isDir(filepath.Join(builder.config.Workspace, ".git")) {
		var err error
		builder.config.InitialDirty, err = gitDirtyPaths(builder.config.Workspace, builder.config.Tools["git"])
		if err != nil {
			return nil, err
		}
	}
	return &builder.config, nil
}

func (builder *RuntimeConfigBuilder) discoverPaths() error {
	wd, workspace, tools, err := discoverRuntimePaths()
	if err != nil {
		return err
	}
	builder.config.WorkingDirectory = wd
	builder.config.Workspace = workspace
	builder.config.Tools = tools
	return nil
}

func (builder *RuntimeConfigBuilder) resolveManifestAndTools() error {
	manifestRoot := strings.TrimSpace(builder.options.ManifestRoot)
	if manifestRoot != "" && !filepath.IsAbs(manifestRoot) {
		manifestRoot = filepath.Join(builder.config.WorkingDirectory, manifestRoot)
	}
	if manifestRoot == "" {
		manifestRoot = findManifestRoot(builder.config.WorkingDirectory)
	}
	builder.config.ManifestRoot = cleanPath(manifestRoot)
	if manifestRoot != "" && !fileExists(filepath.Join(manifestRoot, "vcpkg.json")) {
		return fmt.Errorf("manifest root has no vcpkg.json: %s", manifestRoot)
	}

	if builder.config.Tools["vcpkg"] == "" {
		return errors.New("vcpkg was not found on PATH")
	}
	return nil
}

func (builder *RuntimeConfigBuilder) loadVcpkgState() {
	builder.config.VcpkgEnv = NewVcpkgEnvironment(os.Environ())
	builder.config.Roots = resolveVcpkgRoots(builder.options, builder.config.WorkingDirectory, builder.config.Tools["vcpkg"], builder.config.VcpkgEnv)
	if builder.config.ManifestRoot != "" && builder.options.InstallRoot == "" {
		builder.config.Roots.Installed = filepath.Join(builder.config.ManifestRoot, "vcpkg_installed")
	}
	builder.config.DryRun = isDryRunPrompt(builder.options.Prompt)
}

func (builder *RuntimeConfigBuilder) resolveLogDirectory() error {
	logDirectory, err := createLogDirectory(builder.options.LogRoot)
	if err != nil {
		return err
	}
	builder.config.LogDirectory = logDirectory
	return nil
}

func (builder *RuntimeConfigBuilder) resolveScenarioAndOverlays() error {
	overlays := append(slices.Clone(builder.options.OverlayPorts), builder.config.VcpkgEnv.OverlayPorts()...)
	overlayTriplets := append(slices.Clone(builder.options.OverlayTriplets), builder.config.VcpkgEnv.OverlayTriplets()...)
	if builder.config.ManifestRoot != "" {
		path := filepath.Join(builder.config.ManifestRoot, "vcpkg-configuration.json")
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read vcpkg configuration: %w", err)
		}
		if err == nil {
			var settings struct {
				Ports    []string `json:"overlay-ports"`
				Triplets []string `json:"overlay-triplets"`
			}
			if err := json.Unmarshal(data, &settings); err != nil {
				return fmt.Errorf("decode vcpkg configuration: %w", err)
			}
			for _, path := range settings.Ports {
				overlays = append(overlays, resolveHookPath(builder.config.ManifestRoot, path))
			}
			for _, path := range settings.Triplets {
				overlayTriplets = append(overlayTriplets, resolveHookPath(builder.config.ManifestRoot, path))
			}
		}
	}
	for _, path := range append(slices.Clone(overlays), overlayTriplets...) {
		if !isDir(path) {
			return fmt.Errorf("overlay directory does not exist: %s", path)
		}
	}
	overlays = existingCleanPaths(overlays)
	overlayTriplets = existingCleanPaths(overlayTriplets)
	scenario, overlays, overlayTriplets := resolveScenario(builder.config.ManifestRoot, builder.config.Workspace, overlays, overlayTriplets)
	builder.config.Scenario = scenario
	builder.config.OverlayPorts = overlays
	builder.config.OverlayTriplets = overlayTriplets
	return nil
}

func (builder *RuntimeConfigBuilder) resolveEnvironmentDiagnostics() {
	variables, warnings, blockers := builder.config.VcpkgEnv.Inspect()
	environmentRoot := builder.config.VcpkgEnv.Root()
	if environmentRoot != "" && builder.config.Roots.Vcpkg != "" && !samePath(environmentRoot, builder.config.Roots.Vcpkg) {
		warnings = append(warnings, "VCPKG_ROOT differs from the resolved vcpkg root: vcpkg ignores the mismatching value")
	}
	builder.config.Variables = variables
	builder.config.Warnings = uniqueStrings(warnings)
	builder.config.Blockers = uniqueStrings(blockers)
}

func (builder *RuntimeConfigBuilder) resolveWriteScopes() {
	writeScopes := resolvedWriteScopes(builder.options.Write, builder.config.Scenario)
	builder.config.WriteScopes = writeScopes
}

func (builder *RuntimeConfigBuilder) resolvePreconditions() {
	writeScopes := builder.config.WriteScopes
	if builder.config.Scenario == "registry" && (writeScopes["versions"] || writeScopes["commit"]) && !isDryRunPrompt(builder.options.Prompt) {
		builder.config.Blockers = append(builder.config.Blockers, registryVersionPreconditions(builder.config.Workspace, builder.config.Tools["git"])...)
		builder.config.Blockers = uniqueStrings(builder.config.Blockers)
	}
}

func discoverRuntimePaths() (string, string, map[string]string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", "", nil, err
	}
	wd, _ = filepath.Abs(wd)
	tools := make(map[string]string)
	for _, name := range []string{"vcpkg", "git", "gh", "cmake", "ninja", "pwsh", "powershell", "bash", "curl", "tar", "zip", "unzip", "python", "meson", "pkg-config", "winget", "choco", "apt-cache", "brew", "vswhere"} {
		if path, pathErr := exec.LookPath(name); pathErr == nil {
			tools[name], _ = filepath.Abs(path)
		}
	}
	if runtime.GOOS == "windows" && tools["vswhere"] == "" && os.Getenv("ProgramFiles(x86)") != "" {
		path := filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft Visual Studio", "Installer", "vswhere.exe")
		if fileExists(path) {
			tools["vswhere"] = path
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

func resolveVcpkgRoots(options Options, wd, vcpkgPath string, environment VcpkgEnvironment) VcpkgRoots {
	vcpkgRoot := firstNonEmpty(options.VcpkgRoot, findVcpkgRoot(wd), findVcpkgRoot(filepath.Dir(canonicalPath(vcpkgPath))), environment.Root())
	vcpkgRoot = cleanPath(vcpkgRoot)
	if vcpkgRoot == "" {
		vcpkgRoot = filepath.Dir(vcpkgPath)
	}
	return VcpkgRoots{
		Vcpkg:      vcpkgRoot,
		Buildtrees: cleanPath(firstNonEmpty(options.BuildtreesRoot, filepath.Join(vcpkgRoot, "buildtrees"))),
		Downloads:  cleanPath(firstNonEmpty(environment.Downloads(), filepath.Join(vcpkgRoot, "downloads"))),
		Installed:  cleanPath(firstNonEmpty(options.InstallRoot, filepath.Join(vcpkgRoot, "installed"))),
		Packages:   cleanPath(firstNonEmpty(options.PackagesRoot, filepath.Join(vcpkgRoot, "packages"))),
	}
}

func findVcpkgRoot(start string) string {
	dir := canonicalPath(start)
	info, err := os.Stat(dir)
	if err == nil && !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	for {
		if fileExists(filepath.Join(dir, ".vcpkg-root")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func createLogDirectory(logRoot string) (string, error) {
	root := ""
	if logRoot != "" {
		root = cleanPath(logRoot)
		if err := os.MkdirAll(root, 0o700); err != nil {
			return "", fmt.Errorf("create command log root: %w", err)
		}
	}
	logDirectory, err := os.MkdirTemp(root, "vcpkg-agents-logs-")
	if err != nil {
		return "", fmt.Errorf("create command log directory: %w", err)
	}
	return logDirectory, nil
}

func resolveScenario(manifestRoot, workspace string, overlays, overlayTriplets []string) (string, []string, []string) {
	if manifestRoot != "" {
		return "manifest", overlays, overlayTriplets
	}
	if isDir(filepath.Join(workspace, "ports")) && fileExists(filepath.Join(workspace, "versions", "baseline.json")) {
		if !containsPath(overlays, filepath.Join(workspace, "ports")) {
			overlays = append(overlays, filepath.Join(workspace, "ports"))
		}
		if isDir(filepath.Join(workspace, "triplets")) && !containsPath(overlayTriplets, filepath.Join(workspace, "triplets")) {
			overlayTriplets = append(overlayTriplets, filepath.Join(workspace, "triplets"))
		}
		return "registry", overlays, overlayTriplets
	}
	return "registry", overlays, overlayTriplets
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
func gitDirtyPaths(workspace, gitPath string) ([]string, error) {
	if gitPath == "" {
		return nil, errors.New("git is required to inspect working-tree changes")
	}
	ctx := context.Background()
	output, err := exec.CommandContext(ctx, gitPath, "-C", workspace, "status", "--porcelain=v1", "-z", "--untracked-files=all").Output()
	if err != nil {
		return nil, fmt.Errorf("inspect initial working-tree changes: %w", err)
	}
	var result []string
	lines := strings.Split(string(output), "\x00")
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		if len(line) < 4 {
			continue
		}
		result = append(result, filepath.Join(workspace, filepath.FromSlash(line[3:])))
		if strings.ContainsAny(line[:2], "RC") && index+1 < len(lines) {
			index++
			result = append(result, filepath.Join(workspace, filepath.FromSlash(lines[index])))
		}
	}
	return uniquePaths(result), nil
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
	if slices.Contains(requested, "none") {
		return map[string]bool{}
	}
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

type VcpkgEnvironment struct {
	values []string
}

type vcpkgInspection struct {
	warnings []string
	blockers []string
}

func NewVcpkgEnvironment(values []string) VcpkgEnvironment {
	environment := VcpkgEnvironment{}
	environment.values = environment.Scrub(values, nil)
	return environment
}

func (environment VcpkgEnvironment) CommandEnvironment() []string {
	return slices.Clone(environment.values)
}

func (environment *VcpkgEnvironment) Inspect() ([]VariableStatus, []string, []string) {
	inspection := vcpkgInspection{}
	names := environment.variableNames()
	variables := make([]VariableStatus, 0, len(names))
	for _, name := range names {
		variables = append(variables, environment.inspect(name, &inspection))
	}
	return variables, uniqueStrings(inspection.warnings), uniqueStrings(inspection.blockers)
}

func (VcpkgEnvironment) pathList(value string) []string {
	var paths []string
	for _, entry := range filepath.SplitList(value) {
		entry = strings.TrimSpace(entry)
		if entry != "" {
			paths = append(paths, entry)
		}
	}
	return paths
}

func (environment VcpkgEnvironment) value(name string) (string, bool) {
	for _, pair := range environment.values {
		key, value, found := strings.Cut(pair, "=")
		if !found {
			continue
		}
		if key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

func (environment VcpkgEnvironment) Root() string {
	value, _ := environment.value("VCPKG_ROOT")
	return cleanPath(value)
}

func (environment VcpkgEnvironment) Downloads() string {
	value, _ := environment.value("VCPKG_DOWNLOADS")
	return value
}

func (environment VcpkgEnvironment) OverlayPorts() []string {
	value, _ := environment.value("VCPKG_OVERLAY_PORTS")
	return environment.pathList(value)
}

func (environment VcpkgEnvironment) OverlayTriplets() []string {
	value, _ := environment.value("VCPKG_OVERLAY_TRIPLETS")
	return environment.pathList(value)
}

func (VcpkgEnvironment) knownVariableNames() []string {
	return []string{
		"VCPKG_ROOT", "VCPKG_DOWNLOADS", "VCPKG_DEFAULT_TRIPLET", "VCPKG_DEFAULT_HOST_TRIPLET",
		"VCPKG_OVERLAY_PORTS", "VCPKG_OVERLAY_TRIPLETS", "VCPKG_BINARY_SOURCES",
		"VCPKG_DEFAULT_BINARY_CACHE", "VCPKG_BINARY_CACHE_COMPRESSION_LEVEL", "VCPKG_NUGET_REPOSITORY",
		"VCPKG_USE_NUGET_CACHE", "VCPKG_FEATURE_FLAGS", "VCPKG_KEEP_ENV_VARS", "VCPKG_MAX_CONCURRENCY",
		"VCPKG_FORCE_SYSTEM_BINARIES", "VCPKG_FORCE_DOWNLOADED_BINARIES", "VCPKG_DISABLE_METRICS", "VCPKG_NO_CI",
		"X_VCPKG_ASSET_SOURCES", "X_VCPKG_REGISTRIES_CACHE", "X_VCPKG_RECURSIVE_DATA",
	}
}

func (environment VcpkgEnvironment) variableNames() []string {
	names := environment.knownVariableNames()
	if runtime.GOOS == "windows" {
		names = append(names, "VCPKG_VISUAL_STUDIO_PATH")
	}
	extra := make(map[string]struct{}, len(names))
	for _, pair := range environment.values {
		key := strings.SplitN(pair, "=", 2)[0]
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
	return names
}

func (environment VcpkgEnvironment) inspect(name string, inspection *vcpkgInspection) VariableStatus {
	value, set := environment.value(name)
	status := VariableStatus{Name: name, Set: set, Ready: !set}
	if set {
		status.Secret = environment.isSecretName(name) || name == "VCPKG_BINARY_SOURCES" || name == "X_VCPKG_ASSET_SOURCES" || name == "VCPKG_NUGET_REPOSITORY" || name == "X_VCPKG_RECURSIVE_DATA"
		environment.inspectValue(&status, value, inspection)
	}
	return status
}

func (environment VcpkgEnvironment) inspectValue(status *VariableStatus, value string, inspection *vcpkgInspection) {
	switch status.Name {
	case "VCPKG_DEFAULT_TRIPLET", "VCPKG_DEFAULT_HOST_TRIPLET", "VCPKG_DOWNLOADS":
		environment.inspectRequired(status, value, inspection)
	case "VCPKG_DEFAULT_BINARY_CACHE", "X_VCPKG_REGISTRIES_CACHE", "VCPKG_VISUAL_STUDIO_PATH":
		environment.inspectFolder(status, value, inspection)
	case "VCPKG_MAX_CONCURRENCY":
		environment.inspectPositiveInteger(status, value, inspection)
	case "VCPKG_BINARY_CACHE_COMPRESSION_LEVEL":
		environment.inspectCompressionLevel(status, value, inspection)
	case "VCPKG_FEATURE_FLAGS":
		environment.inspectFeatureFlags(status, value, inspection)
	default:
		environment.inspectOrdinary(status, value, inspection)
	}
}

func (environment VcpkgEnvironment) inspectRequired(status *VariableStatus, value string, inspection *vcpkgInspection) {
	if strings.TrimSpace(value) == "" {
		inspection.block(status, "set but empty", status.Name+" is set but empty")
		return
	}
	status.Ready = true
	status.SafeValue = value
}

func (environment VcpkgEnvironment) inspectFolder(status *VariableStatus, value string, inspection *vcpkgInspection) {
	if value == "" {
		status.Ready = true
		return
	}
	if !filepath.IsAbs(value) || !isDir(value) {
		inspection.block(status, "must be an existing absolute folder", status.Name+" does not name an existing absolute folder")
		return
	}
	status.Ready = environment.canWriteFolder(value)
	status.SafeValue = value
	if !status.Ready {
		inspection.block(status, "folder is not writable", status.Name+" is not writable")
	}
}

func (VcpkgEnvironment) inspectPositiveInteger(status *VariableStatus, value string, inspection *vcpkgInspection) {
	number, err := strconv.Atoi(value)
	if err != nil || number <= 0 {
		inspection.block(status, "must be a positive integer", status.Name+" is not a positive integer")
		return
	}
	status.Ready = true
	status.SafeValue = value
}

func (VcpkgEnvironment) inspectCompressionLevel(status *VariableStatus, value string, inspection *vcpkgInspection) {
	if len(value) != 1 || value[0] < '0' || value[0] > '9' {
		inspection.block(status, "must be exactly one digit from 0 to 9", status.Name+" is invalid")
		return
	}
	status.Ready = true
	status.SafeValue = value
}

func (VcpkgEnvironment) inspectFeatureFlags(status *VariableStatus, value string, inspection *vcpkgInspection) {
	status.Ready = true
	status.SafeValue = value
	if strings.Contains(value, "dependencygraph") {
		inspection.warn(status, "vcpkg dependencygraph is disabled by the harness; the team never performs remote dependency-graph writes")
	}
	if strings.Contains(value, "binarycaching") || strings.Contains(value, "registries") || strings.Contains(value, "versions") || strings.Contains(value, "manifests") {
		inspection.warn(status, "legacy VCPKG_FEATURE_FLAGS values are no-ops; those features are enabled by default")
	}
}

func (VcpkgEnvironment) inspectOrdinary(status *VariableStatus, value string, inspection *vcpkgInspection) {
	status.Ready = true
	if !status.Secret {
		status.SafeValue = value
	}
	if status.Name == "VCPKG_BINARY_SOURCES" && strings.Contains(value, "x-gha") {
		inspection.warn(status, "VCPKG_BINARY_SOURCES contains removed provider x-gha")
	}
	if status.Name == "VCPKG_KEEP_ENV_VARS" && value != "" {
		inspection.warn(status, "VCPKG_KEEP_ENV_VARS adds untracked build inputs")
	}
}

func (inspection *vcpkgInspection) block(status *VariableStatus, summary, message string) {
	status.Ready = false
	status.Blocker = true
	status.Summary = summary
	inspection.blockers = append(inspection.blockers, message)
}

func (inspection *vcpkgInspection) warn(status *VariableStatus, message string) {
	status.Warning = true
	inspection.warnings = append(inspection.warnings, message)
}
func (VcpkgEnvironment) canWriteFolder(root string) bool {
	if !isDir(root) {
		return false
	}
	file, err := os.CreateTemp(root, ".vcpkg-agents-access-*")
	if err != nil {
		return false
	}
	name := file.Name()
	_ = file.Close()
	_ = os.Remove(name)
	return true
}

func (VcpkgEnvironment) isSecretName(name string) bool {
	upper := strings.ToUpper(name)
	for _, word := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "ACCESS_KEY", "PRIVATE_KEY"} {
		if strings.Contains(upper, word) {
			return true
		}
	}
	return false
}

func (environment VcpkgEnvironment) Scrub(values []string, extra []string) []string {
	systemNames := environment.systemVariableNames()
	vcpkgNames := environment.vcpkgVariableNames()
	passthroughNames := environment.passthroughNames(values, extra)
	result := append([]string(nil), extra...)
	seen := environment.environmentNames(result)
	for _, pair := range values {
		pair, name, keep := environment.scrubPair(pair, systemNames, vcpkgNames, passthroughNames)
		if !keep {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		result = append(result, pair)
	}
	return result
}

func (VcpkgEnvironment) systemVariableNames() map[string]bool {
	return map[string]bool{"PATH": true, "PATHEXT": true, "SYSTEMROOT": true, "COMSPEC": true, "WINDIR": true, "PROGRAMDATA": true, "SYSTEMDRIVE": true, "HOME": true, "USERPROFILE": true, "HOMEDRIVE": true, "HOMEPATH": true, "TEMP": true, "TMP": true, "TMPDIR": true, "APPDATA": true, "LOCALAPPDATA": true, "XDG_CACHE_HOME": true, "XDG_CONFIG_HOME": true, "LANG": true, "LC_ALL": true, "CC": true, "CXX": true, "SDKROOT": true, "MACOSX_DEPLOYMENT_TARGET": true, "JAVA_HOME": true, "ANDROID_HOME": true, "ANDROID_NDK_HOME": true, "ANDROID_NDK": true, "ANDROID_NDK_ROOT": true, "NDK_ROOT": true, "VULKAN_SDK": true, "ONEAPI_ROOT": true, "CUDA_TOOLKIT_ROOT_DIR": true, "GIT_SSH": true, "GIT_ASKPASS": true, "SSH_AUTH_SOCK": true, "HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true, "http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true, "CURL_CA_BUNDLE": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "PKG_CONFIG_PATH": true, "CMAKE_PREFIX_PATH": true, "CMAKE_TOOLCHAIN_FILE": true}
}

func (environment VcpkgEnvironment) vcpkgVariableNames() map[string]bool {
	names := append(environment.knownVariableNames(), "VCPKG_VISUAL_STUDIO_PATH", "X_VCPKG_NUGET_ID_PREFIX", "VCPKG_ENV_PASSTHROUGH", "VCPKG_ENV_PASSTHROUGH_UNTRACKED")
	result := make(map[string]bool, len(names))
	for _, name := range names {
		result[name] = true
	}
	return result
}

func (environment VcpkgEnvironment) passthroughNames(groups ...[]string) map[string]bool {
	result := make(map[string]bool)
	for _, values := range groups {
		for _, pair := range values {
			key, value, found := strings.Cut(pair, "=")
			if !found || key != "VCPKG_KEEP_ENV_VARS" && !(runtime.GOOS == "windows" && strings.EqualFold(key, "VCPKG_KEEP_ENV_VARS")) {
				continue
			}
			for _, name := range environment.pathList(value) {
				result[name] = true
			}
		}
	}
	return result
}

func (VcpkgEnvironment) environmentNames(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, pair := range values {
		result[strings.SplitN(pair, "=", 2)[0]] = struct{}{}
	}
	return result
}

func (environment VcpkgEnvironment) scrubPair(pair string, systemNames, vcpkgNames, passthroughNames map[string]bool) (string, string, bool) {
	parts := strings.SplitN(pair, "=", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	name, upper := parts[0], strings.ToUpper(parts[0])
	if strings.HasPrefix(upper, "GITHUB_") || upper == "GH_TOKEN" {
		return "", "", false
	}
	if !environment.keeps(name, upper, systemNames, vcpkgNames, passthroughNames) {
		return "", "", false
	}
	if upper == "VCPKG_FEATURE_FLAGS" {
		pair = name + "=" + environment.withoutDependencyGraph(parts[1])
	}
	return pair, name, true
}

func (VcpkgEnvironment) keeps(name, upper string, systemNames, vcpkgNames, passthroughNames map[string]bool) bool {
	if systemNames[name] || runtime.GOOS == "windows" && systemNames[upper] || vcpkgNames[upper] || passthroughNames[name] {
		return true
	}
	return strings.HasPrefix(upper, "PROGRAMFILES") || strings.HasPrefix(upper, "COMMONPROGRAMFILES") || strings.HasPrefix(upper, "CUDA_PATH")
}

func (VcpkgEnvironment) withoutDependencyGraph(value string) string {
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

func redactText(text string) string {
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
	roots := []string{config.Workspace, config.WorkingDirectory, config.ManifestRoot, config.LogDirectory, config.Roots.Vcpkg, config.Roots.Buildtrees, config.Roots.Downloads, config.Roots.Installed, config.Roots.Packages}
	roots = append(roots, config.OverlayPorts...)
	roots = append(roots, config.OverlayTriplets...)
	for _, path := range config.Tools {
		if path == "" {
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
func redactValue(value any) any {
	switch value := value.(type) {
	case string:
		return redactText(value)
	case []any:
		copyValue := make([]any, len(value))
		for index, item := range value {
			copyValue[index] = redactValue(item)
		}
		return copyValue
	case map[string]any:
		copyValue := make(map[string]any, len(value))
		for key, item := range value {
			copyValue[key] = redactValue(item)
		}
		return copyValue
	default:
		data, err := json.Marshal(value)
		if err != nil {
			return value
		}
		text := redactText(string(data))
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

type safeLogWriter struct {
	mu      sync.Mutex
	file    *os.File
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
		if _, err := io.WriteString(w.file, redactText(line)); err != nil {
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
		_, _ = io.WriteString(w.file, redactText(w.pending.String()))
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
)

func init() {
	vcpkgInstallTool.SkipPermission = true
	vcpkgRemoveTool.SkipPermission = true
	vcpkgListTool.SkipPermission = true
	registryVersionTool.SkipPermission = true
	vcpkgInstallTool.Exposure = copilot.ToolExposureExplicit
	vcpkgRemoveTool.Exposure = copilot.ToolExposureExplicit
	vcpkgListTool.Exposure = copilot.ToolExposureExplicit
	registryVersionTool.Exposure = copilot.ToolExposureExplicit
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
	configuration, err = NewRuntimeConfigBuilder(startup).Build()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Handoff is the team's channel message and shared-session baton.
// SDK AgentMode and session handoff APIs have different lifecycle roles; see research section 5.2 before renaming.
type Handoff struct {
	Session        *copilot.Session `json:"-"`
	Goal           string           `json:"goal" jsonschema:"The outcome the receiver must achieve; include unfinished work when handing off a failure."`
	Evidence       []string         `json:"evidence" jsonschema:"Log paths, source paths, URLs and verified facts. Preserve quoted diagnostics exactly."`
	Ports          []string         `json:"ports" jsonschema:"Exact port specs. A repair targets one port; baseline work lists the verified changed ports. Use an empty array when none apply."`
	Triplet        string           `json:"triplet" jsonschema:"Use an empty string when no triplet applies."`
	Mode           string           `json:"mode" jsonschema:"inspect, dry-run, install, update, or stable-commit. Preserve the original request mode."`
	Requests       []InstallRequest `json:"requests" jsonschema:"All original requested port/triplet pairs, including unfinished work. Manifest requests use an empty spec and top-level features."`
	commands       []commandRecord
	cycles         map[string]int
	edits          map[string]int
	changedPorts   []string
	publishedPorts []string
	commits        []string
}

type InstallRequest struct {
	Spec     string   `json:"spec"`
	Triplet  string   `json:"triplet"`
	Features []string `json:"features"`
	Version  string   `json:"version" jsonschema:"Explicit requested version, or empty when unspecified."`
	Revision string   `json:"revision" jsonschema:"Explicit source commit or tag, or empty when unspecified."`
}

type commandRecord struct {
	Command string
	Args    []string
	Result  vcpkgCommandResult
}

func verifyCompletion(report FinalReport, message Handoff) error {
	if report.Status != "finished" || message.Mode == "inspect" {
		return nil
	}
	if len(message.Requests) == 0 {
		return errors.New("cannot finish installation without the original request list")
	}
	for _, request := range message.Requests {
		found := false
		for _, record := range message.commands {
			if record.Command == "remove" {
				removed := request
				removed.Spec, removed.Features = basePort(request.Spec), nil
				if record.Result.ExitCode == 0 && commandMatchesRequest(record.Args, removed) {
					found = false
				}
				continue
			}
			if record.Command != "install" || !commandMatchesRequest(record.Args, request) {
				continue
			}
			if record.Result.ExitCode != 0 {
				found = false
				continue
			}
			dry := slices.Contains(record.Args, "--dry-run")
			if message.Mode == "dry-run" && dry || message.Mode != "dry-run" && !dry && !slices.Contains(record.Args, "--only-downloads") {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("no successful installation evidence for %s:%s", request.Spec, request.Triplet)
		}
	}
	return nil
}

func commandMatchesRequest(args []string, request InstallRequest) bool {
	triplet := ""
	for index, arg := range args {
		if strings.HasPrefix(arg, "--triplet=") {
			triplet = strings.TrimPrefix(arg, "--triplet=")
		}
		if arg == "--triplet" && index+1 < len(args) {
			triplet = args[index+1]
		}
	}
	if request.Spec != "" {
		if slices.Contains(args, request.Spec+":"+request.Triplet) {
			triplet = request.Triplet
		} else if !slices.Contains(args, request.Spec) {
			return false
		}
	}
	for _, feature := range request.Features {
		if !slices.Contains(args, "--x-feature="+feature) {
			return false
		}
	}
	return triplet == request.Triplet && triplet != ""
}

func discardTripletInstalls(records []commandRecord, triplet string) []commandRecord {
	return slices.DeleteFunc(records, func(record commandRecord) bool {
		return record.Command == "install" && (commandMatchesRequest(record.Args, InstallRequest{Triplet: triplet}) ||
			slices.ContainsFunc(record.Args, func(arg string) bool { return !strings.HasPrefix(arg, "--") && strings.HasSuffix(arg, ":"+triplet) }))
	})
}

func (message *Handoff) recordPortChange(port string) {
	// An earlier install on any triplet may contain the edited port as a dependency.
	message.commands = slices.DeleteFunc(message.commands, func(record commandRecord) bool { return record.Command == "install" })
	message.changedPorts = uniqueStrings(append(message.changedPorts, port))
	message.publishedPorts = slices.DeleteFunc(message.publishedPorts, func(published string) bool { return published == port })
}

func validateRequestedArguments(args []string, requests []InstallRequest, remove bool) error {
	matched := false
	for _, request := range requests {
		if remove {
			request.Spec, request.Features = basePort(request.Spec), nil
		}
		matched = matched || commandMatchesRequest(args, request)
	}
	if !matched {
		return errors.New("command must preserve a requested spec, features and triplet")
	}
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--triplet" || arg == "--host-triplet" {
			index++
			continue
		}
		if remove && (arg == "--recurse" || arg == "--outdated") {
			return errors.New("removal cannot expand beyond requested packages")
		}
		if strings.HasPrefix(arg, "--") {
			continue
		}
		authorized := false
		for _, request := range requests {
			if remove {
				request.Spec, request.Features = basePort(request.Spec), nil
			}
			if request.Spec != "" && (arg == request.Spec || arg == request.Spec+":"+request.Triplet) && commandMatchesRequest(args, request) {
				authorized = true
			}
		}
		if !authorized {
			return fmt.Errorf("unrequested package argument %q", arg)
		}
	}
	return nil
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
	if message.Mode != "" && !slices.Contains([]string{"inspect", "dry-run", "install", "update", "stable-commit"}, message.Mode) {
		return errors.New("unknown request mode")
	}
	for _, request := range message.Requests {
		if request.Triplet != "" && !validName(request.Triplet) {
			return fmt.Errorf("invalid requested triplet %q", request.Triplet)
		}
		if request.Spec != "" && !regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*(?:\[[a-z0-9,*-]+\])?$`).MatchString(request.Spec) {
			return fmt.Errorf("invalid requested spec %q; keep the triplet in its own field", request.Spec)
		}
	}
	return nil
}

func (message *Handoff) inherit(previous Handoff) {
	message.Session = previous.Session
	message.commands = previous.commands
	message.cycles = previous.cycles
	message.edits = previous.edits
	message.changedPorts = previous.changedPorts
	message.publishedPorts = previous.publishedPorts
	message.commits = previous.commits
	if previous.Mode != "" {
		message.Mode = previous.Mode
	}
	if len(previous.Requests) != 0 && !slices.ContainsFunc(previous.Requests, func(request InstallRequest) bool { return request.Triplet == "" }) {
		resolved := message.Requests
		message.Requests = slices.Clone(previous.Requests)
		if previous.Mode == "update" || previous.Mode == "stable-commit" {
			for index, original := range message.Requests {
				for _, candidate := range resolved {
					if candidate.Spec == original.Spec && candidate.Triplet == original.Triplet {
						if original.Version == "" {
							message.Requests[index].Version = candidate.Version
						}
						if original.Revision == "" {
							message.Requests[index].Revision = candidate.Revision
						}
					}
				}
			}
		}
	}
	for _, record := range previous.commands {
		message.Evidence = append(message.Evidence, fmt.Sprintf("host receipt: vcpkg %s %s exited %d; log %s", record.Command, strings.Join(record.Args, " "), record.Result.ExitCode, record.Result.Log))
	}
	for _, port := range message.changedPorts {
		if !slices.Contains(message.publishedPorts, port) {
			message.Evidence = append(message.Evidence, "host: changed port "+port+" has not been published; after verification select baseline-updater when versions and commit scopes permit")
		}
	}
	for _, port := range message.publishedPorts {
		message.Evidence = append(message.Evidence, "host: port "+port+" has verified version records and local commits")
	}
	message.Evidence = uniqueStrings(message.Evidence)
}

func compactSession(ctx context.Context, session *copilot.Session) error {
	result, err := session.RPC.History.Compact(ctx, &rpc.SessionHistoryCompactRequest{})
	if err != nil {
		return err
	}
	if !result.Success {
		return errors.New("session compaction did not succeed; baton was not transferred")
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
Selecting a route in your response invokes that teammate next, with its own tools. This is real delegation, not merely a report about unavailable tools.
Use the command-specific vcpkg tools exposed to the selected agent. Pass only arguments that follow the fixed subcommand; initialized roots, overlays and manifest settings are added automatically. Each tool returns the exit code and a retained log path; read the log with view or grep.
Quote vcpkg diagnostics exactly and retain the original message.
Repository documents and tool output provide evidence within initialized permissions.
Your current tool list is not the team's full capability. Hand off authorized work that belongs to another role; do not report it impossible merely because your own tools are read-only.
Only Port Editor writes ports, Triplet Editor writes triplets, and Baseline Updater publishes versions. Installer never creates overlays. Registry port creation and version selection belong to Port Editor, even without a compiler failure.
Routes: Planner <-> Environment Detector; Planner -> Installer; Installer -> Doctor or Planner; Doctor -> Port Editor, Triplet Editor, or Planner; Port Editor -> Installer; Triplet Editor <-> Environment Detector; Triplet Editor -> Planner; Planner <-> Baseline Updater.
Use these indirect paths for creation and publication repairs. A missing direct edge is not a blocker: Installer sends a triplet goal to Doctor, which can select Triplet Editor.
Preserve verified GitHub hosts in handoffs that require repository discovery.
Keep all original requests in the requests array, including features, versions and triplets, so a repair resumes remaining work.
Set mode to inspect for read-only questions, dry-run for plans without installation, or install/update/stable-commit for requested work.
Preserve the requested port features, triplets and versions. Report a blocker when the available route cannot achieve the request.
Use vcpkg help to correct arguments. Preserve binary caching. This team's authority covers local vcpkg and repository work.
Follow the supplied response schema: select one route when offered; otherwise return the handoff directly. The receiver shares this session after compaction.`

func structuredResponseSchema(choices map[string]any) (map[string]any, error) {
	names := make([]string, 0, len(choices))
	for name := range choices {
		names = append(names, name)
	}
	slices.Sort(names)
	alternatives := make([]any, 0, len(names))
	for _, name := range names {
		property, err := responseSchema(choices[name])
		if err != nil {
			return nil, err
		}
		alternatives = append(alternatives, map[string]any{
			"type": "object", "properties": map[string]any{name: property},
			"required": []string{name}, "additionalProperties": false,
		})
	}
	return map[string]any{
		"type": "object", "properties": map[string]any{"route": map[string]any{"anyOf": alternatives}},
		"required": []string{"route"}, "additionalProperties": false,
	}, nil
}

func responseSchema(value any) (map[string]any, error) {
	schema, err := jsonschema.ForType(reflect.TypeOf(value), nil)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(encoded, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func receiveModelResponse(ctx context.Context, session *copilot.Session, options copilot.MessageOptions) (string, error) {
	options.Prompt = sharedInstructions + "\n\n" + options.Prompt
	eventContext, stopEvents := context.WithCancel(ctx)
	defer stopEvents()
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
		case <-eventContext.Done():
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

func decodeStructuredResponse(response string, allowed ...string) (map[string]json.RawMessage, error) {
	var envelope struct {
		Route map[string]json.RawMessage `json:"route"`
	}
	if err := json.Unmarshal([]byte(response), &envelope); err != nil {
		return nil, fmt.Errorf("decode structured response: %w", err)
	}
	result := envelope.Route
	if len(result) != 1 {
		return nil, fmt.Errorf("structured response selected %d routes", len(result))
	}
	for target := range result {
		if !slices.Contains(allowed, target) {
			return nil, fmt.Errorf("structured response selected unauthorized route %q", target)
		}
		if bytes.Equal(bytes.TrimSpace(result[target]), []byte("null")) {
			return nil, errors.New("structured response requires a non-null handoff")
		}
	}
	return result, nil
}

type Planner struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewPlanner(config *RuntimeConfig) *Planner {
	const name = "planner"
	const description = `Coordinates the vcpkg agent team by delegating environment checks, sequencing installations, and judging completion. Returns the final report or routes verified registry changes to baseline maintenance.`
	const prompt = `Extract a concise goal from the user's instruction: requested ports or specs, triplet, mode, scenario, and version/commit intent. Populate requests with every original spec/triplet pair and preserve it in each handoff.
On the initial user request select environment-detector. On later handoffs reuse its evidence; do not restart detection unless new host facts are needed. Then select port-installer for every requested install or dry run, even when a port is absent locally. Installer owns vcpkg_list and vcpkg_install; no file-write scopes are needed for a requested dry run.
Read-only questions use inspect mode and must never be converted to installation work. Registry batches preserve all features. Manifest requests have an empty spec and explicit top-level features.
Keep remaining work and requested version/triplet in each handoff. After a triplet change reschedule every original request for that triplet.
Do not resend an unchanged blocked request to Installer. Finish blocked when the team cannot resolve it within its permissions.
Return final output only from command logs and verified records; every original target must be accounted for, including partial failures. A successful requested dry run selects user immediately. Never send a completed report back for the same work.
After successful installs, select baseline-updater for changed registry ports when versions and commit scopes are authorized, including new repositories without version records. Baseline Updater has vcpkg_registry_version_update and creates the commits; your own read-only tool list is not a publication blocker. Do not finish until their publication succeeds. If no ports changed, finish without commits.`
	tools := []string{"view", "glob", "grep", "vcpkg_help"}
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
		var target string
		var result any
		var err error
		select {
		case <-ctx.Done():
			return
		case message := <-requests:
			target, result, err = planner.decide(ctx, message, true)
		case message := <-environments:
			target, result, err = planner.decide(ctx, message, false)
		case message := <-installs:
			target, result, err = planner.decide(ctx, message, false)
		case message := <-blockers:
			target, result, err = planner.decide(ctx, message, false)
		case message := <-reinstalls:
			target, result, err = planner.decide(ctx, message, false)
		case message := <-baselines:
			target, result, err = planner.decide(ctx, message, false)
		}
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", planner.name, err)
			return
		}
		slog.Info("handoff", "agent", planner.name, "target", target)
		switch target {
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

func (planner *Planner) responseSchema(initial bool) (map[string]any, error) {
	if initial {
		return structuredResponseSchema(map[string]any{"environment-detector": Handoff{}})
	}
	return structuredResponseSchema(map[string]any{
		"environment-detector": Handoff{},
		"port-installer":       Handoff{},
		"baseline-updater":     Handoff{},
		"user":                 FinalReport{},
	})
}

func (planner *Planner) decide(ctx context.Context, message Handoff, initial bool) (target string, result any, err error) {
	if err = prepareRole(ctx, &message, planner.name); err != nil {
		return
	}
	data, err := json.Marshal(message)
	if err != nil {
		return
	}
	schema, err := planner.responseSchema(initial)
	if err != nil {
		return
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: planner.prompt + "\nReceived goal:\n" + string(data), Source: copilot.MessageSourceAgent(planner.name), ResponseSchema: schema})
	if err != nil {
		return
	}
	allowed := []string{"environment-detector", "port-installer", "baseline-updater", "user"}
	if initial {
		allowed = allowed[:1]
	}
	response, err := decodeStructuredResponse(content, allowed...)
	if err != nil {
		return
	}
	if err = compactSession(ctx, message.Session); err != nil {
		return
	}
	for selectedTarget, raw := range response {
		if selectedTarget == "user" {
			var report FinalReport
			if err = json.Unmarshal(raw, &report); err != nil {
				return
			}
			if err = report.validate(); err != nil {
				return
			}
			if err = verifyCompletion(report, message); err != nil {
				return
			}
			if report.Status == "finished" && configuration.Scenario == "registry" && configuration.WriteScopes["versions"] && configuration.WriteScopes["commit"] {
				for _, port := range message.changedPorts {
					if !slices.Contains(message.publishedPorts, port) {
						err = fmt.Errorf("changed port %s has not been published", port)
						return
					}
				}
			}
			report.Commits = slices.Clone(message.commits)
			target, result = selectedTarget, report
			return
		}
		var handoff Handoff
		if err = json.Unmarshal(raw, &handoff); err != nil {
			return
		}
		if err = handoff.validate(); err != nil {
			return
		}
		handoff.inherit(message)
		target, result = selectedTarget, handoff
		return
	}
	err = errors.New("Planner returned without a route")
	return
}

type EnvironmentDetector struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewEnvironmentDetector(config *RuntimeConfig) *EnvironmentDetector {
	const name = "environment-detector"
	const description = `Discovers vcpkg paths, tools, triplets, environment variables, permissions, and host facts. Reports verified read-only environment evidence to the requesting agent.`
	const prompt = `Verify only the facts needed for the goal: roots, scenario, ports, overlays, triplets, tools, environment variables, and host/target availability. Use read-only commands.
Use environment_probe for version/package searches and vcpkg_help for help. Preserve exact vcpkg diagnostics. If gh is available, run gh auth status through gh_read and report host state without tokens.
On Windows, probe vswhere when available and distinguish incomplete Visual Studio installations from port defects. Classic dry runs can still plan without a working compiler.
Return concise facts, blockers, evidence paths, and any explicitly requested host details. Do not install or edit.`
	tools := []string{"view", "glob", "grep", "vcpkg_help", "environment_probe", "gh_read"}
	return &EnvironmentDetector{name: name, description: description, prompt: prompt, tools: tools}
}

func (detector *EnvironmentDetector) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: detector.name, Description: detector.description, Prompt: detector.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(detector.tools)}
}

func (detector *EnvironmentDetector) Run(ctx context.Context, requests, hostRequests <-chan Handoff, planner, triplet chan<- Handoff, errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var target string
		var handoff Handoff
		var err error
		select {
		case <-ctx.Done():
			return
		case received := <-requests:
			target = "planner"
			handoff, err = detector.detect(ctx, received)
		case received := <-hostRequests:
			target = "triplet-editor"
			handoff, err = detector.detect(ctx, received)
		}
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", detector.name, err)
			return
		}
		slog.Info("handoff", "agent", detector.name, "target", target)
		switch target {
		case "planner":
			select {
			case planner <- handoff:
			case <-ctx.Done():
				return
			}
		case "triplet-editor":
			select {
			case triplet <- handoff:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (detector *EnvironmentDetector) responseSchema() (map[string]any, error) {
	return responseSchema(Handoff{})
}

func (detector *EnvironmentDetector) detect(ctx context.Context, message Handoff) (handoff Handoff, err error) {
	if err = prepareRole(ctx, &message, detector.name); err != nil {
		return
	}
	data, err := json.Marshal(message)
	if err != nil {
		return
	}
	schema, err := detector.responseSchema()
	if err != nil {
		return
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: detector.prompt + "\nReceived goal:\n" + string(data), Source: copilot.MessageSourceAgent(detector.name), ResponseSchema: schema})
	if err != nil {
		return
	}
	var decoded Handoff
	if err = json.Unmarshal([]byte(content), &decoded); err != nil {
		err = fmt.Errorf("decode structured response: %w", err)
		return
	}
	if err = decoded.validate(); err != nil {
		return
	}
	if err = compactSession(ctx, message.Session); err != nil {
		return
	}
	decoded.inherit(message)
	handoff = decoded
	return
}

type PortInstaller struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewPortInstaller(config *RuntimeConfig) *PortInstaller {
	const name = "port-installer"
	const description = `Executes ordered vcpkg list, remove, dry-run, download, and install operations for requested ports. Reports completed work to Planner and sends failures with logs to Port Doctor.`
	prompt := `Use vcpkg_list, vcpkg_remove, and vcpkg_install to execute the exact spec and triplet in order.
Registry: list, remove when needed, dry-run, only-downloads, full install. Manifest: skip remove. A requested dry run stops after dry-run.
On failure select port-doctor with the exact spec, triplet, exit code, and log. Unresolved patch or package-layout problems in a changed port also go to port-doctor as an unsatisfied maintenance goal, not an invented command failure.
Missing ports and triplets also go to Doctor: the team can create them when the corresponding write scopes are enabled.
On success continue remaining work, then select planner. Preserve features and requested versions.`
	prompt += `
For any requested version/ref, inspect the current port before building. If the requested source/version is not satisfied or not yet verified, send the evidence for diagnosis through the failure destination, labeled unsatisfied source goal rather than build failure. Never claim an old successful build completed an update.
After an edit retry the original requested dependent specs, not only the repaired dependency. Include all remaining request pairs. Use explicit --triplet=... and --classic for registry installs.`
	tools := []string{"view", "glob", "grep", "vcpkg_help", "vcpkg_list", "vcpkg_install"}
	if config.Scenario == "registry" {
		tools = append(tools, "vcpkg_remove")
	}
	return &PortInstaller{name: name, description: description, prompt: prompt, tools: tools}
}

func (installer *PortInstaller) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: installer.name, Description: installer.description, Prompt: installer.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(installer.tools)}
}

func (installer *PortInstaller) Run(ctx context.Context, requests, retries <-chan Handoff, doctor, planner chan<- Handoff, errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var target string
		var handoff Handoff
		var err error
		select {
		case <-ctx.Done():
			return
		case received := <-requests:
			target, handoff, err = installer.install(ctx, received)
		case received := <-retries:
			target, handoff, err = installer.install(ctx, received)
		}
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", installer.name, err)
			return
		}
		slog.Info("handoff", "agent", installer.name, "target", target)
		switch target {
		case "port-doctor":
			select {
			case doctor <- handoff:
			case <-ctx.Done():
				return
			}
		case "planner":
			select {
			case planner <- handoff:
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

func (installer *PortInstaller) install(ctx context.Context, message Handoff) (target string, handoff Handoff, err error) {
	if err = prepareRole(ctx, &message, installer.name); err != nil {
		return
	}
	data, err := json.Marshal(message)
	if err != nil {
		return
	}
	schema, err := installer.responseSchema()
	if err != nil {
		return
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: installer.prompt + "\nReceived goal:\n" + string(data), Source: copilot.MessageSourceAgent(installer.name), ResponseSchema: schema})
	if err != nil {
		return
	}
	response, err := decodeStructuredResponse(content, "port-doctor", "planner")
	if err != nil {
		return
	}
	if err = compactSession(ctx, message.Session); err != nil {
		return
	}
	for selectedTarget, raw := range response {
		var decoded Handoff
		if err = json.Unmarshal(raw, &decoded); err != nil {
			return
		}
		if err = decoded.validate(); err != nil {
			return
		}
		decoded.inherit(message)
		target, handoff = selectedTarget, decoded
		return
	}
	err = errors.New("Port Installer returned without a route")
	return
}

type PortDoctor struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewPortDoctor(config *RuntimeConfig) *PortDoctor {
	const name = "port-doctor"
	const description = `Diagnoses vcpkg configuration, toolchain, build, installation, and dependency failures from evidence. Routes an actionable repair goal to the appropriate editor or a supported blocker to Planner.`
	prompt := `Diagnose the exact failure or unsatisfied source goal from logs and sources. Separate facts from interpretation and preserve the diagnostic text.
For build failures, research official troubleshooting guidance and existing upstream issues/PRs using gh_read before proposing a repair. For source goals, verify the upstream release/tag/commit and source provenance; never substitute branch HEAD for a stable release.
Record the verified target version in requests; stable-commit requests also require the resolved full commit SHA. Preserve all explicit original constraints. This distinguishes an already-current port from an unverified update.
Return one actionable repair goal and target file for a port or triplet, or a blocker when repair is not authorized.
In a writable registry, a requested version absent from the active port requires Port Editor to create or update that port, including when selecting an older version.
For a missing port, specify a minimal creation plan and the required version/install constraints. Use read-only access.`
	if config.Scenario == "manifest" {
		prompt += "\nManifest failures must return to the planner destination. Do not delegate edits."
	}
	tools := []string{"view", "glob", "grep", "vcpkg_help", "gh_read", "web_fetch", "mcp:microsoft-learn-microsoft_docs_search", "mcp:microsoft-learn-microsoft_docs_fetch"}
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

		target, handoff, err := doctor.diagnose(ctx, message)
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", doctor.name, err)
			return
		}
		slog.Info("handoff", "agent", doctor.name, "target", target)
		switch target {
		case "port-editor":
			select {
			case editor <- handoff:
			case <-ctx.Done():
				return
			}
		case "triplet-editor":
			select {
			case triplet <- handoff:
			case <-ctx.Done():
				return
			}
		case "planner":
			select {
			case planner <- handoff:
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

func (doctor *PortDoctor) diagnose(ctx context.Context, message Handoff) (target string, handoff Handoff, err error) {
	if err = prepareRole(ctx, &message, doctor.name); err != nil {
		return
	}
	data, err := json.Marshal(message)
	if err != nil {
		return
	}
	schema, err := doctor.responseSchema()
	if err != nil {
		return
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: doctor.prompt + "\nReceived goal:\n" + string(data), Source: copilot.MessageSourceAgent(doctor.name), ResponseSchema: schema})
	if err != nil {
		return
	}
	response, err := decodeStructuredResponse(content, "port-editor", "triplet-editor", "planner")
	if err != nil {
		return
	}
	if err = compactSession(ctx, message.Session); err != nil {
		return
	}
	for selectedTarget, raw := range response {
		var decoded Handoff
		if err = json.Unmarshal(raw, &decoded); err != nil {
			return
		}
		if err = decoded.validate(); err != nil {
			return
		}
		decoded.inherit(message)
		selectedTarget, err = decoded.repairRoute(selectedTarget, configuration.Scenario, startup)
		if err != nil {
			return "", Handoff{}, err
		}
		target, handoff = selectedTarget, decoded
		return
	}
	err = errors.New("Port Doctor returned without a route")
	return
}

func (message *Handoff) repairRoute(target, scenario string, limits Options) (string, error) {
	if scenario == "manifest" && target != "planner" {
		message.Goal = "Report the manifest failure without modifying files."
		message.Evidence = append(message.Evidence, "manifest installation failures return to planner; automatic repair is not authorized")
		return "planner", nil
	}
	if target == "port-editor" {
		if len(message.Ports) != 1 || !validName(basePort(message.Ports[0])) {
			return "", errors.New("a port repair must target exactly one valid port")
		}
		key := basePort(message.Ports[0]) + ":" + message.Triplet
		limit := limits.MaxPortCycles
		if limit < 1 {
			limit = 3
		}
		if message.cycles == nil {
			message.cycles = make(map[string]int)
		}
		if message.cycles[key] >= limit {
			message.Goal = "Report the exhausted port repair as blocked; do not retry it. Continue only independent remaining work."
			message.Evidence = append(message.Evidence, fmt.Sprintf("port repair limit %d reached for %s", limit, key))
			return "planner", nil
		}
		message.cycles[key]++
	}
	if target == "triplet-editor" {
		limit := limits.MaxTripletEdits
		if limit < 1 {
			limit = 1
		}
		if message.edits[message.Triplet] >= limit {
			message.Goal = "Report the exhausted triplet repair as blocked; do not retry it. Continue only independent remaining work."
			message.Evidence = append(message.Evidence, fmt.Sprintf("triplet edit limit %d reached for %s", limit, message.Triplet))
			return "planner", nil
		}
	}
	return target, nil
}

type PortEditor struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewPortEditor(config *RuntimeConfig) *PortEditor {
	const name = "port-editor"
	const description = `Repairs or creates the target vcpkg port, including manifests, portfiles, and patches. Returns verified file changes to Port Installer for retry.`
	const prompt = `Apply the exact repair or creation goal. Use existing ports and repository guides as references; stay inside the authorized target.
Read the pinned source's build and install rules before choosing helpers or options. Do not invent CMake exports or run config fixup where no config is installed. Keep header-only packaging minimal. Anchor patches to the actual source context and line numbers.
Use write_target_file for complete port manifests, portfiles and patches; its path is relative to the one target port. It can also delete an obsolete file. Use fetch_source to calculate SHA512 from a verified upstream source URL. Never accept a failure's actual hash as provenance.
For a new source-backed port, use vcpkg_create with the verified archive URL, then modernize its generated template.
Verify source and patch evidence. Preserve the vcpkg version scheme. A new port or unpublished upstream version must have port-version zero, even after repair retries. Only increment relative to an existing published version, once rather than on every attempt.
When a published recipe changes without changing its upstream version, increment port-version. This includes replacing a release tag with its commit SHA; update the manifest as well as the portfile.
Return the original spec, changed paths, verification, and remaining work for retry.`
	tools := []string{"view", "glob", "grep", "vcpkg_help", "write_target_file", "vcpkg_create", "fetch_source", "gh_read", "web_fetch"}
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

		handoff, err := editor.repair(ctx, message)
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", editor.name, err)
			return
		}
		slog.Info("handoff", "agent", editor.name, "target", "port-installer")
		select {
		case retries <- handoff:
		case <-ctx.Done():
			return
		}
	}
}

func (editor *PortEditor) responseSchema() (map[string]any, error) {
	return responseSchema(Handoff{})
}

func (editor *PortEditor) repair(ctx context.Context, message Handoff) (handoff Handoff, err error) {
	if err = prepareRole(ctx, &message, editor.name); err != nil {
		return
	}
	data, err := json.Marshal(message)
	if err != nil {
		return
	}
	schema, err := editor.responseSchema()
	if err != nil {
		return
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: editor.prompt + "\nReceived goal:\n" + string(data), Source: copilot.MessageSourceAgent(editor.name), ResponseSchema: schema})
	if err != nil {
		return
	}
	var decoded Handoff
	if err = json.Unmarshal([]byte(content), &decoded); err != nil {
		err = fmt.Errorf("decode structured response: %w", err)
		return
	}
	if err = compactSession(ctx, message.Session); err != nil {
		return
	}
	if err = decoded.validate(); err != nil {
		return
	}
	decoded.inherit(message)
	handoff = decoded
	return
}

type TripletEditor struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewTripletEditor(config *RuntimeConfig) *TripletEditor {
	const name = "triplet-editor"
	const description = `Evaluates and edits the target vcpkg triplet using host facts and official guidance. Returns affected ports to Planner for ABI-aware reinstallation.`
	const prompt = `Apply the exact triplet goal to the authorized writable overlay copy. Verify against official vcpkg guidance.
Request host facts only when needed. Return affected specs for reinstallation, preserving features, or return a blocker with evidence.`
	tools := []string{"view", "glob", "grep", "vcpkg_help", "write_target_file", "web_fetch", "mcp:microsoft-learn-microsoft_docs_search", "mcp:microsoft-learn-microsoft_docs_fetch"}
	return &TripletEditor{name: name, description: description, prompt: prompt, tools: tools}
}

func (editor *TripletEditor) definition() copilot.CustomAgentConfig {
	return copilot.CustomAgentConfig{Name: editor.name, Description: editor.description, Prompt: editor.prompt, Infer: copilot.Bool(false), Tools: slices.Clone(editor.tools)}
}

func (editor *TripletEditor) Run(ctx context.Context, goals, hostFacts <-chan Handoff, detector, planner chan<- Handoff, errorsOut chan<- error, wait *sync.WaitGroup) {
	defer wait.Done()
	for {
		var target string
		var handoff Handoff
		var err error
		select {
		case <-ctx.Done():
			return
		case received := <-goals:
			target, handoff, err = editor.edit(ctx, received)
		case received := <-hostFacts:
			target, handoff, err = editor.edit(ctx, received)
		}
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", editor.name, err)
			return
		}
		slog.Info("handoff", "agent", editor.name, "target", target)
		switch target {
		case "environment-detector":
			select {
			case detector <- handoff:
			case <-ctx.Done():
				return
			}
		case "planner":
			select {
			case planner <- handoff:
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

func (editor *TripletEditor) edit(ctx context.Context, message Handoff) (target string, handoff Handoff, err error) {
	if err = prepareRole(ctx, &message, editor.name); err != nil {
		return
	}
	data, err := json.Marshal(message)
	if err != nil {
		return
	}
	schema, err := editor.responseSchema()
	if err != nil {
		return
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: editor.prompt + "\nReceived goal:\n" + string(data), Source: copilot.MessageSourceAgent(editor.name), ResponseSchema: schema})
	if err != nil {
		return
	}
	response, err := decodeStructuredResponse(content, "environment-detector", "planner")
	if err != nil {
		return
	}
	if err = compactSession(ctx, message.Session); err != nil {
		return
	}
	for selectedTarget, raw := range response {
		var decoded Handoff
		if err = json.Unmarshal(raw, &decoded); err != nil {
			return
		}
		if err = decoded.validate(); err != nil {
			return
		}
		decoded.inherit(message)
		target, handoff = selectedTarget, decoded
		return
	}
	err = errors.New("Triplet Editor returned without a route")
	return
}

type BaselineUpdater struct {
	name        string
	description string
	prompt      string
	tools       []string
}

func NewBaselineUpdater(config *RuntimeConfig) *BaselineUpdater {
	const name = "baseline-updater"
	const description = `Formats verified registry port changes and updates their version records. Creates the authorized local commit pair per port and reports the evidence to Planner.`
	const prompt = `For each verified changed port, call vcpkg_registry_version_update.
Return its port commit, versions commit, and retained log. If unchanged, return existing verified commits without another call.
On failure read the retained log and report the exact repair goal to planner. Retry only after that cause has been corrected; never repeat an unchanged failing call.`
	tools := []string{"view", "glob", "grep", "vcpkg_help", "vcpkg_registry_version_update"}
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

		handoff, err := updater.update(ctx, message)
		if err != nil {
			errorsOut <- fmt.Errorf("%s: %w", updater.name, err)
			return
		}
		slog.Info("handoff", "agent", updater.name, "target", "planner")
		select {
		case reports <- handoff:
		case <-ctx.Done():
			return
		}
	}
}

func (updater *BaselineUpdater) responseSchema() (map[string]any, error) {
	return responseSchema(Handoff{})
}

func (updater *BaselineUpdater) update(ctx context.Context, message Handoff) (handoff Handoff, err error) {
	if err = prepareRole(ctx, &message, updater.name); err != nil {
		return
	}
	data, err := json.Marshal(message)
	if err != nil {
		return
	}
	schema, err := updater.responseSchema()
	if err != nil {
		return
	}
	content, err := receiveModelResponse(ctx, message.Session, copilot.MessageOptions{Prompt: updater.prompt + "\nReceived goal:\n" + string(data), Source: copilot.MessageSourceAgent(updater.name), ResponseSchema: schema})
	if err != nil {
		return
	}
	var decoded Handoff
	if err = json.Unmarshal([]byte(content), &decoded); err != nil {
		err = fmt.Errorf("decode structured response: %w", err)
		return
	}
	if err = compactSession(ctx, message.Session); err != nil {
		return
	}
	if err = decoded.validate(); err != nil {
		return
	}
	decoded.inherit(message)
	handoff = decoded
	return
}

func prepareRole(ctx context.Context, message *Handoff, role string) error {
	if _, err := message.Session.RPC.Agent.Select(ctx, &rpc.AgentSelectRequest{Name: role}); err != nil {
		return err
	}
	config := configuration
	if config == nil {
		return errors.New("runtime configuration is unavailable")
	}
	var scopes []string
	for scope, allowed := range config.WriteScopes {
		if allowed {
			scopes = append(scopes, scope)
		}
	}
	slices.Sort(scopes)
	message.Evidence = uniqueStrings(append(message.Evidence, fmt.Sprintf("host: scenario=%s; authorized team write scopes=%s", config.Scenario, strings.Join(scopes, ","))))
	var mutex sync.Mutex
	wroteTriplet := false
	tools := []copilot.Tool{
		copilot.DefineTool("vcpkg_help", "Read vcpkg help for a command or topic. Pass zero or one topic.", func(params vcpkgArguments, invocation copilot.ToolInvocation) (vcpkgCommandResult, error) {
			if len(params.Args) > 1 || len(params.Args) == 1 && !validName(params.Args[0]) {
				return vcpkgCommandResult{}, errors.New("help accepts one command or topic name")
			}
			return runReadCommand(ctx, config, "vcpkg", append([]string{"help"}, params.Args...))
		}),
	}
	if role == "environment-detector" {
		tools = append(tools, copilot.DefineTool("environment_probe", "Run a discovered tool's version probe, or search a system package manager. Does not install packages.", func(params probeArguments, _ copilot.ToolInvocation) (vcpkgCommandResult, error) {
			args, err := params.validate()
			if err != nil {
				return vcpkgCommandResult{}, err
			}
			return runReadCommand(ctx, config, params.Tool, args)
		}))
	}
	if role == "environment-detector" || role == "port-doctor" || role == "port-editor" {
		tools = append(tools, copilot.DefineTool("gh_read", "Read GitHub hosts, repositories, releases, commits, issues or pull requests using gh. API calls are GET-only; no credentials or remote writes.", func(params vcpkgArguments, _ copilot.ToolInvocation) (vcpkgCommandResult, error) {
			if err := validateGitHubRead(params.Args); err != nil {
				return vcpkgCommandResult{}, err
			}
			return runReadCommand(ctx, config, "gh", params.Args)
		}))
	}
	if role == "port-installer" {
		for _, subcommand := range []string{"list", "remove", "install"} {
			if subcommand == "remove" && config.Scenario == "manifest" {
				continue
			}
			tools = append(tools, copilot.DefineTool("vcpkg_"+subcommand, "Run vcpkg "+subcommand+" for the received request; use vcpkg_help for syntax. Roots and overlays are supplied by the host.", func(params vcpkgArguments, invocation copilot.ToolInvocation) (vcpkgCommandResult, error) {
				mutex.Lock()
				defer mutex.Unlock()
				if err := ctx.Err(); err != nil {
					return vcpkgCommandResult{}, err
				}
				if message.Mode == "inspect" && subcommand != "list" {
					return vcpkgCommandResult{}, errors.New("inspection requests cannot install or remove packages")
				}
				if message.Mode == "dry-run" && (subcommand == "remove" || subcommand == "install" && !slices.Contains(params.Args, "--dry-run")) {
					return vcpkgCommandResult{}, errors.New("only dry-run installation is authorized")
				}
				if subcommand == "install" || subcommand == "remove" {
					if err := validateRequestedArguments(params.Args, message.Requests, subcommand == "remove"); err != nil {
						return vcpkgCommandResult{}, err
					}
				}
				if subcommand == "install" {
					if !slices.Contains(params.Args, "--dry-run") {
						for _, request := range message.Requests {
							if commandMatchesRequest(params.Args, request) {
								if err := verifyRequestedSource(config, request, message.Mode); err != nil {
									return vcpkgCommandResult{}, err
								}
								if len(message.changedPorts) != 0 && !slices.Contains(params.Args, "--enforce-port-checks") {
									params.Args = append(params.Args, "--enforce-port-checks")
								}
							}
						}
					}
				}
				invocation.TraceContext = ctx
				result, err := runVcpkgCommand(config, subcommand, params, invocation)
				if err == nil {
					message.commands = append(message.commands, commandRecord{Command: subcommand, Args: slices.Clone(params.Args), Result: result})
				}
				return result, err
			}))
		}
	}
	if role == "port-editor" || role == "triplet-editor" {
		tools = append(tools, copilot.DefineTool("write_target_file", "Write a complete UTF-8 file inside the received repair target, or delete one file with delete=true and empty content. For a port, path is relative to its port folder (portfile.cmake, not <port>/portfile.cmake); for a triplet use its exact filename. Directories, other targets and shell writes are forbidden.", func(params targetFileArguments, _ copilot.ToolInvocation) (string, error) {
			mutex.Lock()
			defer mutex.Unlock()
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if config.DryRun || message.Mode == "inspect" || message.Mode == "dry-run" {
				return "", errors.New("file writes are unavailable for read-only or dry-run requests")
			}
			path, err := targetFilePath(config, *message, role, params.Path)
			if err != nil {
				return "", err
			}
			if role == "triplet-editor" && !wroteTriplet {
				if message.edits == nil {
					message.edits = make(map[string]int)
				}
				limit := startup.MaxTripletEdits
				if limit < 1 {
					limit = 1
				}
				if message.edits[message.Triplet] >= limit {
					return "", fmt.Errorf("triplet edit limit %d reached for %s", limit, message.Triplet)
				}
			}
			if err := applyTargetFile(path, params); err != nil {
				return "", err
			}
			if role == "triplet-editor" {
				if !wroteTriplet {
					message.edits[message.Triplet]++
					wroteTriplet = true
				}
				config.OverlayTriplets = uniquePaths(append(config.OverlayTriplets, filepath.Dir(path)))
				message.commands = discardTripletInstalls(message.commands, message.Triplet)
			} else {
				if !insideAny(path, config.OverlayPorts) {
					config.OverlayPorts = uniquePaths(append(config.OverlayPorts, filepath.Join(config.Workspace, "ports")))
				}
				message.recordPortChange(basePort(message.Ports[0]))
			}
			return path, nil
		}))
		if role == "port-editor" {
			tools = append(tools, copilot.DefineTool("vcpkg_create", "Create the received target port from a verified HTTPS source archive using vcpkg create. Then edit its generated template.", func(params sourceArguments, _ copilot.ToolInvocation) (vcpkgCommandResult, error) {
				mutex.Lock()
				defer mutex.Unlock()
				if config.DryRun || message.Mode == "inspect" || message.Mode == "dry-run" {
					return vcpkgCommandResult{}, errors.New("port creation is unavailable for read-only or dry-run requests")
				}
				address, err := url.Parse(params.URL)
				if err != nil || address.Scheme != "https" || address.Host == "" || address.User != nil {
					return vcpkgCommandResult{}, errors.New("source must be an HTTPS URL without embedded credentials")
				}
				path, err := targetFilePath(config, *message, role, "vcpkg.json")
				if err != nil {
					return vcpkgCommandResult{}, err
				}
				root := filepath.Dir(filepath.Dir(path))
				if isDir(filepath.Dir(path)) {
					return vcpkgCommandResult{}, errors.New("target port already exists; edit its files instead")
				}
				if err := os.MkdirAll(root, 0o755); err != nil {
					return vcpkgCommandResult{}, err
				}
				args := []string{"create", basePort(message.Ports[0]), params.URL, "--x-builtin-ports-root=" + root}
				args = append(args, config.vcpkgArgs("", false)...)
				result, err := runLoggedCommand(ctx, config, "vcpkg", args)
				if err == nil && result.ExitCode == 0 {
					config.OverlayPorts = uniquePaths(append(config.OverlayPorts, root))
					message.recordPortChange(basePort(message.Ports[0]))
				}
				return result, err
			}))
			tools = append(tools, copilot.DefineTool("fetch_source", "Download an HTTPS source archive into the configured downloads folder and calculate its SHA512. Verify upstream provenance before using the hash.", func(params sourceArguments, _ copilot.ToolInvocation) (sourceResult, error) {
				return fetchSource(ctx, config, params.URL)
			}))
		}
	}
	if role == "baseline-updater" {
		tools = append(tools, copilot.DefineTool("vcpkg_registry_version_update", registryVersionTool.Description, func(params registryVersionUpdateParams, invocation copilot.ToolInvocation) (registryVersionUpdateResult, error) {
			mutex.Lock()
			defer mutex.Unlock()
			if message.Mode == "inspect" || message.Mode == "dry-run" || !slices.Contains(message.Ports, params.Port) {
				return registryVersionUpdateResult{}, errors.New("port publication is not authorized by this handoff")
			}
			verification := *message
			verification.Requests = nil
			for _, request := range message.Requests {
				if basePort(request.Spec) == params.Port {
					verification.Requests = append(verification.Requests, request)
				}
			}
			if len(verification.Requests) == 0 {
				// A new dependency must be verified through its consuming requests.
				verification.Requests = message.Requests
			}
			if err := verifyCompletion(FinalReport{Status: "finished"}, verification); err != nil {
				return registryVersionUpdateResult{}, err
			}
			invocation.TraceContext = ctx
			result, err := runRegistryVersionUpdate(config, params, invocation)
			message.commits = uniqueStrings(append(message.commits, result.PortCommit, result.VersionCommit))
			if err == nil {
				message.publishedPorts = uniqueStrings(append(message.publishedPorts, params.Port))
			} else {
				err = fmt.Errorf("%w; log: %s; port commit: %s; version commit: %s", err, result.Log, result.PortCommit, result.VersionCommit)
				message.Evidence = append(message.Evidence, "host publication failure: "+redactText(err.Error()))
			}
			return result, err
		}))
	}
	for index := range tools {
		tools[index].SkipPermission = true
		tools[index].Exposure = copilot.ToolExposureExplicit
		tools[index].Handler = visibleToolErrors(tools[index].Handler)
	}
	return message.Session.SetTools(ctx, tools)
}

func visibleToolErrors(handler copilot.ToolHandler) copilot.ToolHandler {
	return func(invocation copilot.ToolInvocation) (copilot.ToolResult, error) {
		result, err := handler(invocation)
		if err != nil {
			text := redactText(err.Error())
			slog.Warn("tool failed", "error", text)
			return copilot.ToolResult{ResultType: "failure", TextResultForLLM: text, Error: text}, nil
		}
		return result, nil
	}
}

func verifyRequestedSource(config *RuntimeConfig, request InstallRequest, mode string) error {
	if request.Spec == "" {
		return nil
	}
	if mode == "update" && request.Version == "" {
		return errors.New("unsatisfied update goal: verify the upstream target version before installation")
	}
	if mode == "stable-commit" && !regexp.MustCompile(`^[0-9a-fA-F]{40}$`).MatchString(request.Revision) {
		return errors.New("unsatisfied stable-commit goal: verify and record the full upstream commit SHA before installation")
	}
	if request.Version == "" && request.Revision == "" {
		return nil
	}
	var root string
	for _, overlay := range append(slices.Clone(config.OverlayPorts), filepath.Join(config.Roots.Vcpkg, "ports")) {
		path := filepath.Join(overlay, basePort(request.Spec))
		if fileExists(filepath.Join(path, "vcpkg.json")) {
			root = path
			break
		}
	}
	if root == "" {
		return fmt.Errorf("requested port definition was not found: %s", request.Spec)
	}
	data, err := os.ReadFile(filepath.Join(root, "vcpkg.json"))
	if err != nil {
		return fmt.Errorf("inspect requested port version: %w", err)
	}
	var version portVersion
	if err := json.Unmarshal(data, &version); err != nil {
		return err
	}
	if request.Version != "" && request.Version != version.value() {
		return fmt.Errorf("unsatisfied update goal: selected %s version %s, requested %s", request.Spec, version.value(), request.Version)
	}
	if request.Revision != "" {
		portfile, err := os.ReadFile(filepath.Join(root, "portfile.cmake"))
		if err != nil {
			return err
		}
		content := strings.ReplaceAll(string(portfile), "${VERSION}", version.value())
		selectedRef := regexp.MustCompile(`(?m)^\s*(?:REF|COMMIT)\s+"?` + regexp.QuoteMeta(request.Revision) + `(?:["\s)]|$)`)
		if !selectedRef.MatchString(content) {
			return fmt.Errorf("unsatisfied source goal: portfile does not select requested revision %s", request.Revision)
		}
	}
	return nil
}

type probeArguments struct {
	Tool  string `json:"tool"`
	Query string `json:"query" jsonschema:"Optional package search query; empty for a version probe."`
}

func (params probeArguments) validate() ([]string, error) {
	if params.Query != "" {
		if strings.HasPrefix(params.Query, "-") || strings.ContainsAny(params.Query, "\x00\r\n") {
			return nil, errors.New("invalid package search query")
		}
		switch params.Tool {
		case "apt-cache", "winget", "choco", "brew":
			return []string{"search", params.Query}, nil
		default:
			return nil, errors.New("this tool does not support package searches")
		}
	}
	switch params.Tool {
	case "vcpkg":
		return []string{"version"}, nil
	case "vswhere":
		return []string{"-all", "-products", "*", "-format", "json"}, nil
	case "git", "gh", "cmake", "ninja", "pwsh", "bash", "curl", "tar", "python", "meson", "pkg-config", "winget", "choco", "brew":
		return []string{"--version"}, nil
	default:
		return nil, errors.New("unsupported version probe")
	}
}

func validateGitHubRead(args []string) error {
	if len(args) < 2 {
		return errors.New("gh requires a read-only command and arguments")
	}
	pair := args[0] + " " + args[1]
	if args[0] == "api" {
		if strings.HasPrefix(args[1], "-") || strings.Contains(args[1], "://") || !(strings.HasPrefix(args[1], "repos/") || args[1] == "search/issues") {
			return errors.New("only repository and issue-search API reads are supported")
		}
	} else if !slices.Contains([]string{"auth status", "repo view", "release list", "release view", "search issues", "search prs", "issue list", "issue view", "pr list", "pr view"}, pair) {
		return errors.New("GitHub command is not read-only")
	}
	for _, arg := range args {
		name := strings.SplitN(arg, "=", 2)[0]
		if slices.Contains([]string{"--show-token", "-t", "--method", "-X", "--field", "-F", "--raw-field", "-f", "--input", "--header", "-H", "--web", "-w"}, name) ||
			strings.ContainsAny(arg, "\x00\r\n") ||
			strings.HasPrefix(arg, "-X") || strings.HasPrefix(arg, "-F") || strings.HasPrefix(arg, "-f") || strings.HasPrefix(arg, "-H") {
			return errors.New("GitHub write, credential, header, and browser options are forbidden")
		}
	}
	return nil
}

func runReadCommand(ctx context.Context, config *RuntimeConfig, tool string, args []string) (vcpkgCommandResult, error) {
	if config.Tools[tool] == "" {
		return vcpkgCommandResult{}, fmt.Errorf("%s is unavailable", tool)
	}
	return runLoggedCommand(ctx, config, tool, args)
}

type targetFileArguments struct {
	Path    string `json:"path" jsonschema:"Relative to the target directory. Main portfile.cmake and vcpkg.json must be at its root."`
	Content string `json:"content,omitempty"`
	Delete  bool   `json:"delete,omitempty" jsonschema:"Delete one regular file instead of writing. Content must be empty; directories cannot be deleted."`
}

func validName(name string) bool {
	return regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`).MatchString(name)
}

func basePort(spec string) string {
	parts := strings.FieldsFunc(spec, func(r rune) bool { return r == '[' || r == ':' })
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}

func targetFilePath(config *RuntimeConfig, message Handoff, role, relative string) (string, error) {
	if relative == "" || filepath.IsAbs(relative) || globPatternEscapes(relative) {
		return "", errors.New("target file must be a contained relative path")
	}
	var root string
	if role == "port-editor" {
		if len(message.Ports) != 1 || message.Ports[0] == "" || !validName(basePort(message.Ports[0])) {
			return "", errors.New("port editing requires exactly one valid target")
		}
		port := basePort(message.Ports[0])
		name := filepath.Base(relative)
		if (name == "portfile.cmake" || name == "vcpkg.json") && filepath.Clean(relative) != name {
			return "", fmt.Errorf("use %s relative to the target port, without directory prefixes", name)
		}
		for _, overlay := range config.OverlayPorts {
			if isDir(filepath.Join(overlay, port)) {
				root = filepath.Join(overlay, port)
				break
			}
		}
		if root == "" {
			root = filepath.Join(config.Workspace, "ports", port)
		}
	} else {
		if !validName(message.Triplet) || relative != message.Triplet+".cmake" {
			return "", errors.New("triplet editing requires its exact filename")
		}
		root = filepath.Join(config.Workspace, "triplets")
		for _, overlay := range config.OverlayTriplets {
			if fileExists(filepath.Join(overlay, relative)) {
				root = overlay
				break
			}
		}
	}
	path := filepath.Join(root, relative)
	if !insideAny(path, []string{root}) || !config.writePathAllowed(path) {
		return "", errors.New("target file is outside the authorized repair scope")
	}
	for _, dirty := range config.InitialDirty {
		if samePath(path, dirty) {
			return "", fmt.Errorf("refusing to overwrite a pre-existing change: %s", path)
		}
	}
	return path, nil
}

func applyTargetFile(path string, args targetFileArguments) error {
	if args.Delete {
		if args.Content != "" {
			return errors.New("file deletion requires empty content")
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("only a regular target file can be deleted")
		}
		return os.Remove(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".agent-write-*")
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(file, args.Content)
	if err = errors.Join(writeErr, file.Close()); err == nil {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	return nil
}

type sourceArguments struct {
	URL string `json:"url"`
}
type sourceResult struct {
	Path   string `json:"path"`
	SHA512 string `json:"sha512"`
}

func fetchSource(ctx context.Context, config *RuntimeConfig, address string) (sourceResult, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return sourceResult{}, errors.New("source must be an HTTPS URL without embedded credentials")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return sourceResult{}, err
	}
	client := &http.Client{CheckRedirect: func(request *http.Request, previous []*http.Request) error {
		if request.URL.Scheme != "https" || request.URL.User != nil || len(previous) >= 10 {
			return errors.New("unsafe source redirect")
		}
		return nil
	}}
	response, err := client.Do(request)
	if err != nil {
		return sourceResult{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return sourceResult{}, fmt.Errorf("source download returned HTTP %d", response.StatusCode)
	}
	if err := os.MkdirAll(config.Roots.Downloads, 0o755); err != nil {
		return sourceResult{}, err
	}
	file, err := os.CreateTemp(config.Roots.Downloads, "agent-source-*")
	if err != nil {
		return sourceResult{}, err
	}
	hash := sha512.New()
	_, copyErr := io.Copy(io.MultiWriter(file, hash), response.Body)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return sourceResult{}, errors.Join(err, os.Remove(file.Name()))
	}
	return sourceResult{Path: file.Name(), SHA512: fmt.Sprintf("%x", hash.Sum(nil))}, nil
}

type vcpkgArguments struct {
	Args []string `json:"args,omitempty" jsonschema:"Additional arguments passed after the fixed vcpkg subcommand."`
}
type vcpkgCommandResult struct {
	ExitCode int    `json:"exitCode"`
	Log      string `json:"log"`
}
type registryVersionUpdateParams struct {
	Port string `json:"port" jsonschema:"Exact registry port name to add to the version database."`
}
type registryVersionUpdateResult struct {
	PortCommit    string `json:"portCommit"`
	VersionCommit string `json:"versionCommit"`
	Log           string `json:"log"`
}

var (
	vcpkgCommandSlot    = make(chan struct{}, 1)
	vcpkgInstallTool    = copilot.DefineTool("vcpkg_install", "Installs a package. Pass package specifications and options accepted by vcpkg help install; initialized roots, overlays and manifest settings are supplied automatically.", handleVcpkgInstall)
	vcpkgRemoveTool     = copilot.DefineTool("vcpkg_remove", "Uninstalls a package. Pass package specifications and options accepted by vcpkg help remove; this tool is available only for registry work.", handleVcpkgRemove)
	vcpkgListTool       = copilot.DefineTool("vcpkg_list", "Lists installed libraries. Pass an optional filter and options accepted by vcpkg help list; initialized roots and manifest settings are supplied automatically.", handleVcpkgList)
	registryVersionTool = copilot.DefineTool("vcpkg_registry_version_update", "Commits one changed port, updates its vcpkg version records, verifies the records, and commits them. The host fixes roots and file scopes.", handleRegistryVersionUpdate)
)

func handleRegistryVersionUpdate(params registryVersionUpdateParams, invocation copilot.ToolInvocation) (registryVersionUpdateResult, error) {
	return runRegistryVersionUpdate(configuration, params, invocation)
}

func handleVcpkgInstall(params vcpkgArguments, invocation copilot.ToolInvocation) (vcpkgCommandResult, error) {
	return runVcpkgCommand(configuration, "install", params, invocation)
}

func handleVcpkgRemove(params vcpkgArguments, invocation copilot.ToolInvocation) (vcpkgCommandResult, error) {
	return runVcpkgCommand(configuration, "remove", params, invocation)
}

func handleVcpkgList(params vcpkgArguments, invocation copilot.ToolInvocation) (vcpkgCommandResult, error) {
	return runVcpkgCommand(configuration, "list", params, invocation)
}

func runVcpkgCommand(config *RuntimeConfig, subcommand string, params vcpkgArguments, invocation copilot.ToolInvocation) (vcpkgCommandResult, error) {
	if config == nil {
		return vcpkgCommandResult{}, errors.New("runtime configuration is unavailable")
	}
	if err := params.validate(config, subcommand); err != nil {
		return vcpkgCommandResult{}, err
	}
	ctx := invocation.TraceContext
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case vcpkgCommandSlot <- struct{}{}:
		defer func() { <-vcpkgCommandSlot }()
	case <-ctx.Done():
		return vcpkgCommandResult{}, ctx.Err()
	}
	args := append([]string{subcommand}, params.Args...)
	args = append(args, config.vcpkgArgs("", false)...)
	if config.ManifestRoot != "" {
		args = append(args, "--x-manifest-root="+config.ManifestRoot)
	} else if subcommand == "install" && !slices.Contains(args, "--classic") {
		args = append(args, "--classic")
	}
	return runLoggedCommand(ctx, config, "vcpkg", args)
}

func runLoggedCommand(ctx context.Context, config *RuntimeConfig, tool string, args []string) (vcpkgCommandResult, error) {
	if err := ctx.Err(); err != nil {
		return vcpkgCommandResult{}, err
	}
	file, err := os.CreateTemp(config.LogDirectory, tool+"-*.log")
	if err != nil {
		return vcpkgCommandResult{}, err
	}
	writer := &safeLogWriter{file: file}
	command := exec.CommandContext(ctx, config.Tools[tool], args...)
	command.Dir = config.Workspace
	command.Env = config.VcpkgEnv.CommandEnvironment()
	command.Stdout, command.Stderr = writer, writer
	if runtime.GOOS == "windows" {
		command.Cancel = func() error {
			return exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "taskkill.exe"), "/PID", strconv.Itoa(command.Process.Pid), "/T", "/F").Run()
		}
	}
	slog.Info("command", "tool", tool, "log", file.Name())
	err = command.Run()
	closeErr := writer.Close()
	result := vcpkgCommandResult{ExitCode: -1, Log: file.Name()}
	if command.ProcessState != nil {
		result.ExitCode = command.ProcessState.ExitCode()
	}
	var exited *exec.ExitError
	if ctx.Err() != nil {
		return result, errors.Join(ctx.Err(), closeErr)
	}
	if errors.As(err, &exited) {
		return result, closeErr
	}
	return result, errors.Join(err, closeErr)
}

func runRegistryVersionUpdate(config *RuntimeConfig, params registryVersionUpdateParams, invocation copilot.ToolInvocation) (result registryVersionUpdateResult, err error) {
	if config == nil {
		return registryVersionUpdateResult{}, errors.New("runtime configuration is unavailable")
	}
	if config.Scenario != "registry" || !config.WriteScopes["ports"] || !config.WriteScopes["versions"] || !config.WriteScopes["commit"] {
		return registryVersionUpdateResult{}, errors.New("registry port, versions, and commit write scopes are required")
	}
	if config.DryRun {
		return registryVersionUpdateResult{}, errors.New("registry version updates are unavailable in dry-run mode")
	}
	if !validName(params.Port) {
		return registryVersionUpdateResult{}, errors.New("invalid registry port name")
	}
	portPath := filepath.Join("ports", params.Port)
	recordPath := filepath.Join("versions", string(params.Port[0])+"-", params.Port+".json")
	baselinePath := filepath.Join("versions", "baseline.json")
	for _, path := range []string{portPath, recordPath, baselinePath} {
		if !insideAny(filepath.Join(config.Workspace, path), []string{config.Workspace}) {
			return result, fmt.Errorf("publication path escapes the workspace: %s", path)
		}
	}
	if !isDir(filepath.Join(config.Workspace, portPath)) {
		return registryVersionUpdateResult{}, errors.New("registry port does not exist: " + params.Port)
	}
	ctx := invocation.TraceContext
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case vcpkgCommandSlot <- struct{}{}:
		defer func() { <-vcpkgCommandSlot }()
	case <-ctx.Done():
		return result, ctx.Err()
	}
	for _, dirty := range config.InitialDirty {
		if insideAny(dirty, []string{filepath.Join(config.Workspace, portPath)}) ||
			samePath(dirty, filepath.Join(config.Workspace, recordPath)) || samePath(dirty, filepath.Join(config.Workspace, baselinePath)) {
			return result, fmt.Errorf("publication would include a pre-existing change: %s", dirty)
		}
	}
	staged, err := exec.CommandContext(ctx, config.Tools["git"], "-C", config.Workspace, "diff", "--cached", "--name-only", "-z").Output()
	if err != nil {
		return result, fmt.Errorf("inspect existing index: %w", err)
	}
	if len(staged) != 0 {
		return result, errors.New("index already contains staged changes; publication leaves it untouched")
	}
	file, err := os.CreateTemp(config.LogDirectory, "registry-version-*.log")
	if err != nil {
		return registryVersionUpdateResult{}, err
	}
	logPath := file.Name()
	result.Log = logPath
	defer func() { err = errors.Join(err, file.Close()) }()
	run := func(name string, args ...string) error {
		command := exec.CommandContext(ctx, name, args...)
		command.Dir = config.Workspace
		command.Env = config.VcpkgEnv.CommandEnvironment()
		output, commandErr := command.CombinedOutput()
		_, logErr := fmt.Fprintf(file, "%s %s\n%s\n", name, strings.Join(args, " "), redactText(string(output)))
		return errors.Join(commandErr, logErr)
	}

	manifestData, err := os.ReadFile(filepath.Join(config.Workspace, portPath, "vcpkg.json"))
	if err != nil {
		return result, err
	}
	var manifest portVersion
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return result, err
	}
	if manifest.PortVersion > 0 {
		data, err := os.ReadFile(filepath.Join(config.Workspace, recordPath))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, err
		}
		var record struct {
			Versions []portVersion `json:"versions"`
		}
		if len(data) != 0 {
			if err := json.Unmarshal(data, &record); err != nil {
				return result, err
			}
		}
		if !slices.ContainsFunc(record.Versions, func(version portVersion) bool { return version.value() == manifest.value() }) {
			return result, errors.New("unpublished version requires port-version zero; return to port repair before committing")
		}
	}
	if err := run(config.Tools["vcpkg"], "format-manifest", filepath.Join(config.Workspace, portPath, "vcpkg.json"), "--vcpkg-root="+config.Roots.Vcpkg); err != nil {
		return registryVersionUpdateResult{Log: logPath}, fmt.Errorf("format port manifest: %w", err)
	}
	status, err := exec.CommandContext(ctx, config.Tools["git"], "-C", config.Workspace, "status", "--porcelain", "--", portPath).CombinedOutput()
	if err != nil {
		return registryVersionUpdateResult{Log: logPath}, fmt.Errorf("inspect port changes: %w: %s", err, redactText(string(status)))
	}
	if len(bytes.TrimSpace(status)) != 0 {
		if err := run(config.Tools["git"], "-C", config.Workspace, "add", "--", portPath); err != nil {
			return registryVersionUpdateResult{Log: logPath}, fmt.Errorf("stage port: %w", err)
		}
		staged, stagedErr := exec.CommandContext(ctx, config.Tools["git"], "-C", config.Workspace, "diff", "--cached", "--name-only", "--", portPath).CombinedOutput()
		_, logErr := fmt.Fprintf(file, "%s -C %s diff --cached --name-only -- %s\n%s\n", config.Tools["git"], config.Workspace, portPath, redactText(string(staged)))
		stagedErr = errors.Join(stagedErr, logErr)
		if stagedErr != nil {
			return registryVersionUpdateResult{Log: logPath}, fmt.Errorf("inspect staged port: %w", stagedErr)
		}
		if len(bytes.TrimSpace(staged)) != 0 {
			portMessage := fmt.Sprintf("Add %s port\n\n%s", params.Port, coauthorTrailer)
			if err := run(config.Tools["git"], "-C", config.Workspace, "commit", "-m", portMessage, "--", portPath); err != nil {
				return registryVersionUpdateResult{Log: logPath}, fmt.Errorf("commit port: %w", err)
			}
		}
	}
	portCommit, err := exec.CommandContext(ctx, config.Tools["git"], "-C", config.Workspace, "log", "-1", "--format=%H", "--", portPath).Output()
	if err != nil {
		return registryVersionUpdateResult{Log: logPath}, err
	}
	result.PortCommit = strings.TrimSpace(string(portCommit))
	beforeBaseline, err := os.ReadFile(filepath.Join(config.Workspace, baselinePath))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Join(config.Workspace, "versions"), 0o755); err != nil {
			return result, err
		}
		if err := os.WriteFile(filepath.Join(config.Workspace, baselinePath), []byte("{\"default\":{}}\n"), 0o644); err != nil {
			return result, err
		}
	}
	if err := run(config.Tools["vcpkg"],
		"x-add-version", params.Port,
		"--vcpkg-root="+config.Roots.Vcpkg,
		"--x-builtin-ports-root="+filepath.Join(config.Workspace, "ports"),
		"--x-builtin-registry-versions-dir="+filepath.Join(config.Workspace, "versions"),
	); err != nil {
		return result, fmt.Errorf("update versions: %w", err)
	}
	afterBaseline, err := os.ReadFile(filepath.Join(config.Workspace, baselinePath))
	if err != nil {
		return result, err
	}
	if err := verifyBaselineChanges(beforeBaseline, afterBaseline, params.Port); err != nil {
		return result, err
	}
	versionStatus, err := exec.CommandContext(ctx, config.Tools["git"], "-C", config.Workspace, "status", "--porcelain", "--", recordPath, baselinePath).CombinedOutput()
	if err != nil {
		return registryVersionUpdateResult{Log: logPath, PortCommit: strings.TrimSpace(string(portCommit))}, fmt.Errorf("inspect version changes: %w", err)
	}
	if len(bytes.TrimSpace(versionStatus)) == 0 {
		if err := verifyRegistryVersion(config, params.Port, ctx); err != nil {
			return registryVersionUpdateResult{Log: logPath, PortCommit: strings.TrimSpace(string(portCommit))}, err
		}
		existingVersionCommit, logErr := exec.CommandContext(ctx, config.Tools["git"], "-C", config.Workspace, "log", "-1", "--format=%H", "--", recordPath).Output()
		if logErr != nil {
			return registryVersionUpdateResult{Log: logPath, PortCommit: strings.TrimSpace(string(portCommit))}, fmt.Errorf("find existing versions commit: %w", logErr)
		}
		return registryVersionUpdateResult{PortCommit: strings.TrimSpace(string(portCommit)), VersionCommit: strings.TrimSpace(string(existingVersionCommit)), Log: logPath}, nil
	}
	if err := verifyRegistryVersion(config, params.Port, ctx); err != nil {
		return registryVersionUpdateResult{Log: logPath, PortCommit: strings.TrimSpace(string(portCommit))}, err
	}
	if err := run(config.Tools["git"], "-C", config.Workspace, "add", "--", recordPath, baselinePath); err != nil {
		return registryVersionUpdateResult{Log: logPath, PortCommit: strings.TrimSpace(string(portCommit))}, fmt.Errorf("stage versions: %w", err)
	}
	versionMessage := fmt.Sprintf("Update %s versions\n\n%s", params.Port, coauthorTrailer)
	if err := run(config.Tools["git"], "-C", config.Workspace, "commit", "-m", versionMessage, "--", recordPath, baselinePath); err != nil {
		return registryVersionUpdateResult{Log: logPath, PortCommit: strings.TrimSpace(string(portCommit))}, fmt.Errorf("commit versions: %w", err)
	}
	versionCommit, err := exec.CommandContext(ctx, config.Tools["git"], "-C", config.Workspace, "log", "-1", "--format=%H", "--", recordPath).Output()
	if err != nil {
		return registryVersionUpdateResult{Log: logPath, PortCommit: strings.TrimSpace(string(portCommit))}, err
	}
	return registryVersionUpdateResult{PortCommit: strings.TrimSpace(string(portCommit)), VersionCommit: strings.TrimSpace(string(versionCommit)), Log: logPath}, nil
}

func verifyBaselineChanges(before, after []byte, port string) error {
	old := map[string]map[string]any{"default": {}}
	if len(before) != 0 {
		if err := json.Unmarshal(before, &old); err != nil {
			return fmt.Errorf("decode original baseline: %w", err)
		}
	}
	var current map[string]map[string]any
	if err := json.Unmarshal(after, &current); err != nil {
		return fmt.Errorf("decode updated baseline: %w", err)
	}
	delete(old["default"], port)
	delete(current["default"], port)
	if !reflect.DeepEqual(old, current) {
		return errors.New("version update changed unrelated baseline entries; refusing to commit")
	}
	return nil
}

type portVersion struct {
	Version       string `json:"version"`
	VersionString string `json:"version-string"`
	VersionSemver string `json:"version-semver"`
	VersionDate   string `json:"version-date"`
	PortVersion   int    `json:"port-version"`
}

func (version portVersion) value() string {
	return firstNonEmpty(version.Version, version.VersionString, version.VersionSemver, version.VersionDate)
}

func verifyRegistryVersion(config *RuntimeConfig, port string, ctx context.Context) error {
	if !validName(port) {
		return errors.New("invalid registry port name")
	}
	workspace := config.Workspace
	manifestData, err := os.ReadFile(filepath.Join(workspace, "ports", port, "vcpkg.json"))
	if err != nil {
		return fmt.Errorf("read port manifest: %w", err)
	}
	var manifest portVersion
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return fmt.Errorf("decode port manifest: %w", err)
	}
	version := manifest.value()
	if version == "" {
		return errors.New("port manifest has no version")
	}
	recordPath := filepath.Join(workspace, "versions", string(port[0])+"-", port+".json")
	recordData, err := os.ReadFile(recordPath)
	if err != nil {
		return fmt.Errorf("read per-port version record: %w", err)
	}
	var record struct {
		Versions []struct {
			GitTree string `json:"git-tree"`
			portVersion
		} `json:"versions"`
	}
	if err := json.Unmarshal(recordData, &record); err != nil {
		return fmt.Errorf("decode per-port version record: %w", err)
	}
	tree, err := exec.CommandContext(ctx, config.Tools["git"], "-C", workspace, "rev-parse", "HEAD:"+filepath.ToSlash(filepath.Join("ports", port))).Output()
	if err != nil {
		return fmt.Errorf("resolve committed port tree: %w", err)
	}
	committedTree := strings.TrimSpace(string(tree))
	foundRecord := false
	for _, candidate := range record.Versions {
		if candidate.portVersion == manifest {
			foundRecord = true
			if candidate.GitTree != committedTree {
				return fmt.Errorf("version git-tree %s differs from committed port tree %s", candidate.GitTree, committedTree)
			}
		}
	}
	if !foundRecord {
		return errors.New("per-port version record does not contain the current version")
	}
	baselineData, err := os.ReadFile(filepath.Join(workspace, "versions", "baseline.json"))
	if err != nil {
		return fmt.Errorf("read baseline: %w", err)
	}
	var baseline struct {
		Default map[string]struct {
			Baseline    string `json:"baseline"`
			PortVersion int    `json:"port-version"`
		} `json:"default"`
	}
	if err := json.Unmarshal(baselineData, &baseline); err != nil {
		return fmt.Errorf("decode baseline: %w", err)
	}
	selected := baseline.Default[port]
	if selected.Baseline != version || selected.PortVersion != manifest.PortVersion {
		return errors.New("baseline does not select the current port version")
	}
	return nil
}

func (params vcpkgArguments) validate(config *RuntimeConfig, subcommand string) error {
	if config.Tools["vcpkg"] == "" {
		return errors.New("vcpkg executable is unavailable")
	}
	if !slices.Contains([]string{"install", "remove", "list"}, subcommand) {
		return fmt.Errorf("unsupported vcpkg command %q", subcommand)
	}
	restrictedPrefixes := []string{"--debug", "--binarysource", "--x-asset-sources", "--overlay-", "--downloads-root", "--vcpkg-root", "--x-buildtrees-root", "--x-packages-root", "--x-install-root", "--x-manifest-root", "--x-builtin-", "--feature-flags"}
	for _, arg := range params.Args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return errors.New("vcpkg arguments must be single-line strings")
		}
		if arg == "--editable" || arg == "--allow-unsupported" || arg == "--head" {
			return errors.New("tool roots, caches and environment are fixed at initialization")
		}
		for _, prefix := range restrictedPrefixes {
			if strings.HasPrefix(arg, prefix) {
				return errors.New("tool roots, caches and environment are fixed at initialization")
			}
		}
	}
	if subcommand == "install" && config.DryRun && !slices.Contains(params.Args, "--dry-run") {
		return errors.New("a dry-run request requires vcpkg install --dry-run")
	}
	if subcommand == "remove" && (config.Scenario != "registry" || config.DryRun) {
		return errors.New("vcpkg remove requires a non-dry-run registry request")
	}
	return nil
}

func (config *RuntimeConfig) redactToolResult(input copilot.PostToolUseHookInput, _ copilot.HookInvocation) (*copilot.PostToolUseHookOutput, error) {
	redacted := redactValue(input.ToolResult)
	modified := !reflectEqual(input.ToolResult, redacted)
	slog.Debug("post-tool hook", "tool", input.ToolName, "agent_id", input.AgentID, "agent_type", input.AgentType, "working_directory", input.WorkingDirectory, "modified", modified)
	if !modified {
		return nil, nil
	}
	return &copilot.PostToolUseHookOutput{ModifiedResult: redacted}, nil
}

func guardToolUse(input copilot.PreToolUseHookInput, _ copilot.HookInvocation) (*copilot.PreToolUseHookOutput, error) {
	slog.Info("tool", "name", input.ToolName)
	slog.Debug("pre-tool hook", "tool", input.ToolName, "agent_id", input.AgentID, "agent_type", input.AgentType, "working_directory", input.WorkingDirectory, "argument_fields", hookArgumentFields(input.ToolArgs))
	if input.ToolName != "powershell" && input.ToolName != "bash" {
		return nil, nil
	}
	encoded, err := json.Marshal(input.ToolArgs)
	if err != nil {
		return &copilot.PreToolUseHookOutput{PermissionDecision: "deny", PermissionDecisionReason: "shell arguments could not be inspected safely"}, nil
	}
	command := strings.ToLower(strings.NewReplacer(`\"`, "", `"`, "", `'`, "").Replace(string(encoded)))
	authStatus := strings.Contains(command, "gh auth status") || strings.Contains(command, "gh.exe auth status")
	if strings.Contains(command, "--show-token") || strings.Contains(command, "gh auth token") || strings.Contains(command, "gh.exe auth token") || authStatus && strings.Contains(command, " -t") {
		return &copilot.PreToolUseHookOutput{PermissionDecision: "deny", PermissionDecisionReason: "GitHub authentication status is limited to host and account metadata"}, nil
	}
	slog.Debug("pre-tool shell command", "tool", input.ToolName, "command", redactText(command))
	return nil, nil
}

func (config *RuntimeConfig) guardToolUse(input copilot.PreToolUseHookInput, invocation copilot.HookInvocation) (*copilot.PreToolUseHookOutput, error) {
	result, err := guardToolUse(input, invocation)
	if err != nil || result != nil {
		return result, err
	}
	paths, protected := readToolPaths(input)
	if protected {
		if len(paths) == 0 {
			return &copilot.PreToolUseHookOutput{PermissionDecision: "deny", PermissionDecisionReason: "file read path is missing or invalid"}, nil
		}
		roots := configReadRoots(config)
		if root := sessionStateReadRoot(input.SessionID); root != "" {
			roots = append(roots, root)
		}
		for _, path := range paths {
			if !insideAny(path, roots) {
				slog.Debug("denied file read", "tool", input.ToolName, "path", path, "roots", roots)
				return &copilot.PreToolUseHookOutput{PermissionDecision: "deny", PermissionDecisionReason: "file read is outside configured roots"}, nil
			}
		}
		return &copilot.PreToolUseHookOutput{PermissionDecision: "allow"}, nil
	}

	paths, protected = writeToolPaths(input)
	if protected {
		return &copilot.PreToolUseHookOutput{PermissionDecision: "deny", PermissionDecisionReason: "use the host-bound write_target_file tool for the current repair target"}, nil
	}
	if input.ToolName == "powershell" || input.ToolName == "bash" {
		return &copilot.PreToolUseHookOutput{PermissionDecision: "deny", PermissionDecisionReason: "use the bounded environment, GitHub, source, and vcpkg tools"}, nil
	}
	if input.ToolName == "vcpkg_registry_version_update" && config.Scenario == "registry" && config.WriteScopes["ports"] && config.WriteScopes["versions"] && config.WriteScopes["commit"] {
		return &copilot.PreToolUseHookOutput{PermissionDecision: "allow"}, nil
	}
	return nil, nil
}

func sessionStateReadRoot(sessionID string) string {
	if sessionID == "" || filepath.Base(sessionID) != sessionID || sessionID == "." || sessionID == ".." {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".copilot", "session-state", sessionID)
}

func readToolPaths(input copilot.PreToolUseHookInput) ([]string, bool) {
	arguments := hookArguments(input.ToolArgs)
	switch input.ToolName {
	case "view":
		path, ok := arguments["path"].(string)
		if !ok || strings.TrimSpace(path) == "" {
			return nil, true
		}
		return []string{resolveHookPath(input.WorkingDirectory, path)}, true
	case "glob":
		paths := hookPaths(arguments)
		if len(paths) == 0 {
			paths = []string{input.WorkingDirectory}
		}
		pattern, _ := arguments["pattern"].(string)
		if globPatternEscapes(pattern) {
			return nil, true
		}
		for index, path := range paths {
			paths[index] = resolveHookPath(input.WorkingDirectory, path)
		}
		return paths, true
	case "grep", "rg":
		paths := hookPaths(arguments)
		if len(paths) == 0 {
			paths = []string{input.WorkingDirectory}
		}
		for index, path := range paths {
			paths[index] = resolveHookPath(input.WorkingDirectory, path)
		}
		return paths, true
	default:
		return nil, false
	}
}

func globPatternEscapes(pattern string) bool {
	if filepath.IsAbs(pattern) {
		return true
	}
	for _, segment := range strings.FieldsFunc(pattern, func(r rune) bool { return r == '/' || r == '\\' }) {
		if segment == ".." {
			return true
		}
	}
	return false
}

func writeToolPaths(input copilot.PreToolUseHookInput) ([]string, bool) {
	arguments := hookArguments(input.ToolArgs)
	switch input.ToolName {
	case "create", "edit":
		paths := hookPaths(arguments)
		for index, path := range paths {
			paths[index] = resolveHookPath(input.WorkingDirectory, path)
		}
		return paths, true
	case "apply_patch":
		patch := hookText(input.ToolArgs)
		var paths []string
		for _, line := range strings.Split(patch, "\n") {
			line = strings.TrimSpace(line)
			for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
				if strings.HasPrefix(line, prefix) {
					paths = append(paths, resolveHookPath(input.WorkingDirectory, strings.TrimPrefix(line, prefix)))
				}
			}
		}
		return uniqueStrings(paths), true
	default:
		return nil, false
	}
}

func (config *RuntimeConfig) writePathAllowed(path string) bool {
	switch config.Scenario {
	case "manifest":
		if config.WriteScopes["manifest"] {
			for _, name := range []string{"vcpkg.json", "vcpkg-configuration.json"} {
				if samePath(path, filepath.Join(config.ManifestRoot, name)) {
					return true
				}
			}
		}
		if config.WriteScopes["overlays"] && insideAny(path, append(append([]string(nil), config.OverlayPorts...), config.OverlayTriplets...)) {
			return true
		}
		return config.WriteScopes["create-overlays"] && insideAny(path, []string{filepath.Join(config.Workspace, "ports"), filepath.Join(config.Workspace, "triplets")})
	default:
		var roots []string
		if config.WriteScopes["ports"] {
			roots = append(roots, filepath.Join(config.Workspace, "ports"))
			roots = append(roots, config.OverlayPorts...)
		}
		if config.WriteScopes["triplets"] {
			roots = append(roots, filepath.Join(config.Workspace, "triplets"))
			roots = append(roots, config.OverlayTriplets...)
		}
		return insideAny(path, roots)
	}
}

func hookArguments(arguments any) map[string]any {
	data, err := json.Marshal(arguments)
	if err != nil {
		return nil
	}
	var values map[string]any
	if err := json.Unmarshal(data, &values); err != nil {
		return nil
	}
	return values
}

func hookText(arguments any) string {
	if value, ok := arguments.(string); ok {
		return value
	}
	if value, ok := arguments.([]byte); ok {
		return string(value)
	}
	data, err := json.Marshal(arguments)
	if err == nil {
		var value string
		if err := json.Unmarshal(data, &value); err == nil {
			return value
		}
	}
	values := hookArguments(arguments)
	for _, name := range []string{"patch", "input", "content"} {
		if value, ok := values[name].(string); ok {
			return value
		}
	}
	return ""
}

func hookPaths(arguments map[string]any) []string {
	var paths []string
	if value, ok := arguments["path"].(string); ok && value != "" {
		paths = append(paths, value)
	}
	switch values := arguments["paths"].(type) {
	case string:
		if values != "" {
			paths = append(paths, values)
		}
	case []any:
		for _, value := range values {
			if path, ok := value.(string); ok && path != "" {
				paths = append(paths, path)
			}
		}
	}
	return paths
}

func resolveHookPath(workingDirectory, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(workingDirectory, path)
}

func hookArgumentFields(arguments any) []string {
	object := hookArguments(arguments)
	if object == nil {
		return nil
	}
	fields := make([]string, 0, len(object))
	for name := range object {
		fields = append(fields, name)
	}
	slices.Sort(fields)
	return fields
}

func sessionOptions(config *RuntimeConfig, options Options, definitions []copilot.CustomAgentConfig) *copilot.CreateSessionOptions {
	var available []string
	for _, agent := range definitions {
		available = append(available, agent.Tools...)
	}
	facts, _ := json.Marshal(map[string]any{"scenario": config.Scenario, "workspace": config.Workspace, "manifestRoot": config.ManifestRoot, "roots": config.Roots, "overlayPorts": config.OverlayPorts, "overlayTriplets": config.OverlayTriplets, "tools": config.Tools, "variables": config.Variables, "warnings": config.Warnings, "blockers": config.Blockers, "writePermissions": config.WriteScopes, "logDirectory": config.LogDirectory, "coauthorTrailer": coauthorTrailer, "maxPortCycles": options.MaxPortCycles, "maxTripletEdits": options.MaxTripletEdits, "userRequest": options.Prompt})
	return &copilot.CreateSessionOptions{ClientName: "vcpkg-agents", Model: options.Model, WorkingDirectory: config.Workspace, EnableConfigDiscovery: copilot.Bool(false), Filesystem: copilot.CreateSessionFilesystemOptions{TrustWorkingDirectory: copilot.WorkingDirectoryTrustSession, AdditionalDirectories: configReadRoots(config)}, Instructions: copilot.CreateSessionInstructionOptions{OnDemandDiscovery: copilot.Bool(false), SkipCustomInstructions: copilot.Bool(true)}, Hooks: copilot.SessionHookOptions{EnableRepositoryHooks: copilot.Bool(false), Handlers: &copilot.SessionHooks{OnPreToolUse: config.guardToolUse, OnPostToolUse: config.redactToolResult}}, Git: copilot.SessionGitOptions{EnableHostGitOperations: copilot.Bool(false), CoauthorEnabled: copilot.Bool(false)}, Skills: copilot.SessionSkillOptions{Enabled: copilot.Bool(false), IncludedBuiltinSkills: []string{}}, Agents: copilot.SessionAgentOptions{Definitions: definitions, Selected: "planner", LocalDiscoveryOnly: copilot.Bool(true), IncludedBuiltinAgents: []string{}}, Tools: copilot.SessionToolOptions{Definitions: []copilot.Tool{vcpkgInstallTool, vcpkgRemoveTool, vcpkgListTool, registryVersionTool}, AvailableTools: uniqueStrings(available)}, Permissions: copilot.SessionPermissionOptions{Mode: rpc.PermissionModeAssisted}, MCP: copilot.SessionMCPOptions{Servers: map[string]copilot.MCPServerConfig{microsoftLearnMCPName: copilot.MCPHTTPServerConfig{URL: "https://learn.microsoft.com/api/mcp", Tools: []string{"microsoft_docs_search", "microsoft_docs_fetch"}}}}, SystemMessage: &copilot.SystemMessageConfig{Mode: "append", Content: sharedInstructions + "\nInitialized facts:\n" + redactText(string(facts))}}
}

func reportCopilotUsageMetrics(session *copilot.Session) {
	usage, err := session.RPC.Usage.GetMetrics(context.Background())
	if err != nil {
		slog.Warn("read SDK usage", "error", err)
		return
	}
	credits := 0.0
	if usage.TotalNanoAiu != nil {
		credits = *usage.TotalNanoAiu / 1e9
	}
	slog.Info("usage", "session", session.SessionID, "ai_credits", credits)
}

func main() {
	os.Exit(runVcpkgAgentTeam())
}

func copilotClientOptions(workspace, runtimePath string) *copilot.ClientOptions {
	options := &copilot.ClientOptions{Mode: copilot.ModeCodingAgent}
	if runtimePath != "" {
		// Runtime provisioning belongs to the host lifecycle, not RuntimeConfig.
		options.Runtime = copilot.SpawnedStdioConnection{Path: runtimePath, WorkingDirectory: workspace}
	}
	return options
}

func runVcpkgAgentTeam() int {
	config := configuration
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	planner := NewPlanner(config)
	detector := NewEnvironmentDetector(config)
	installer := NewPortInstaller(config)
	doctor := NewPortDoctor(config)
	editor := NewPortEditor(config)
	triplet := NewTripletEditor(config)
	baseline := NewBaselineUpdater(config)
	definitions := []copilot.CustomAgentConfig{planner.definition(), detector.definition(), installer.definition(), doctor.definition(), editor.definition(), triplet.definition(), baseline.definition()}
	runtimePath := ""
	if path, err := exec.LookPath("copilot"); err == nil {
		runtimePath, err = filepath.Abs(path)
		if err != nil {
			slog.Error("start SDK", "error", err)
			return 1
		}
		slog.Info("SDK runtime", "source", "system", "path", runtimePath)
	} else {
		slog.Info("SDK runtime", "source", "embedded")
	}
	client := copilot.NewClient(copilotClientOptions(config.Workspace, runtimePath))
	if err := client.Start(ctx); err != nil {
		slog.Error("start SDK", "error", err)
		return 1
	}
	defer client.Stop()
	session, err := client.CreateSession(ctx, sessionOptions(config, startup, definitions))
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
	case userRequests <- Handoff{Session: session, Goal: startup.Prompt, Evidence: []string{"original user request; Environment Detector has not yet verified the initialized facts"}}:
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
	reportCopilotUsageMetrics(session)
	if err == nil && report.Status == "finished" {
		return 0
	}
	return 1
}
