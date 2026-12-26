package handlers

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fasthttp/router"
	billy "github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/objectstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// ============================================================================
// Git binary availability check
// ============================================================================

// gitBinaryPath holds the resolved path to the git binary, or empty if unavailable.
var gitBinaryPath string

func init() {
	gitBinaryPath, _ = exec.LookPath("git")
}

// CheckGitAvailability returns true if the git binary is available on PATH.
func CheckGitAvailability() bool {
	return gitBinaryPath != ""
}

// maxSkillGitRepoSize caps assembled git repo payloads before they are materialized into memfs.
const maxSkillGitRepoSize = 500 * 1024 * 1024 // 500 MB

// skillURLClient is a dedicated HTTP client for fetching URL-sourced skill content.
// Uses an SSRF-safe transport that blocks connections to non-public IPs, so an
// admin-configured source_url cannot point at internal infrastructure. Once the
// server installs its HTTP client factory (SetSkillFetchHTTPClientFactory), fetches
// honour the global proxy for API traffic under the same SSRF policy.
var skillURLClient = &http.Client{
	Timeout:   15 * time.Second,
	Transport: skillFetchTransport{},
}

// skillURLPolicy is the SSRF policy for skill fetches, direct or proxied.
var skillURLPolicy = network.SSRFPolicyWithDialTimeout(10*time.Second, nil)

// skillDirectTransport serves skill fetches before a factory is installed.
var skillDirectTransport = &http.Transport{DialContext: network.SSRFSafeDialContext(10 * time.Second)}

// skillHTTPClients is the server's HTTP client factory, once installed.
var skillHTTPClients atomic.Pointer[network.HTTPClientFactory]

// SetSkillFetchHTTPClientFactory routes URL-sourced skill fetches through factory, so
// they honour the global proxy for API traffic. The server calls it at startup.
func SetSkillFetchHTTPClientFactory(factory *network.HTTPClientFactory) {
	skillHTTPClients.Store(factory)
}

// skillFetchTransport picks the factory's policy transport when one is installed.
type skillFetchTransport struct{}

func (skillFetchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if factory := skillHTTPClients.Load(); factory != nil {
		return factory.PolicyTransport(network.ClientPurposeAPI, skillURLPolicy).RoundTrip(req)
	}
	return skillDirectTransport.RoundTrip(req)
}

// fetchURLSafe fetches content from a URL with SSRF protection, timeout, and size cap.
// Used by both serveSkillFile and fetchFileContentForArchive.
func fetchURLSafe(ctx context.Context, rawURL string) ([]byte, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("blocked non-HTTP(S) scheme: %s", parsed.Scheme)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	resp, err := skillURLClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("URL returned status %d", resp.StatusCode)
	}

	limited := io.LimitReader(resp.Body, configstore.MaxSkillFileContentSize+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if int64(len(data)) > configstore.MaxSkillFileContentSize {
		return nil, fmt.Errorf("response exceeds %d MB size limit", configstore.MaxSkillFileContentSize/(1024*1024))
	}
	return data, nil
}

// ============================================================================
// SkillsServingHandler — public (no auth) marketplace and download endpoints
// ============================================================================

// SkillsServingHandler serves skill marketplace catalogs, plugin manifests,
// composed SKILL.md files, individual file content, and zip archives.
// All routes are public — intentionally NOT wrapped with auth middlewares.
type SkillsServingHandler struct {
	config       *lib.Config
	store        configstore.ConfigStore
	objectStore  objectstore.ObjectStore // nullable — may not be configured
	gitAvailable bool
	gitRepos     *skillsGitRepoCache
}

// NewSkillsServingHandler creates a new SkillsServingHandler. config is required. store is nil when
// the config store is disabled; the routes then answer 503 from RequireConfigStoreMiddleware.
// objectStore may be nil, in which case skill files are read from the database.
func NewSkillsServingHandler(store configstore.ConfigStore, objectStore objectstore.ObjectStore, config *lib.Config) (*SkillsServingHandler, error) {
	if config == nil {
		return nil, MissingDependency("skills serving", "config")
	}
	return &SkillsServingHandler{config: config, store: store, objectStore: objectStore, gitAvailable: CheckGitAvailability(), gitRepos: newSkillsGitRepoCache()}, nil
}

// Close removes every cached bare repository export. Call it on server shutdown.
func (h *SkillsServingHandler) Close() {
	if h == nil || h.gitRepos == nil {
		return
	}
	h.gitRepos.purge()
}

// RegisterRoutes registers public serving endpoints.
// These routes are intentionally NOT wrapped with auth middlewares — marketplace
// URLs cannot carry credentials securely. Every route serves skills from the config
// store, so each one is still guarded by RequireConfigStoreMiddleware.
func (h *SkillsServingHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	guard := RequireConfigStoreMiddleware(h.store)
	// Git-based marketplace routes only registered when git binary is available,
	// since Claude Code and Codex require git clone support.
	if h.gitAvailable {
		// Claude Code and Claude Desktop/Cowork marketplace
		claudeMarketplaceBase := "/api/skills/serve/claude-code.git"
		r.GET("/api/skills/serve/claude-code/.claude-plugin/marketplace.json", lib.ChainMiddlewares(h.claudeCodeMarketplace, guard, h.requireMarketplaceURL))
		r.GET(claudeMarketplaceBase+"/info/refs", lib.ChainMiddlewares(h.claudeCodeMarketplaceGit(), guard, h.requireMarketplaceURL))
		r.POST(claudeMarketplaceBase+"/git-upload-pack", lib.ChainMiddlewares(h.claudeCodeMarketplaceGit(), guard, h.requireMarketplaceURL))

		// Codex marketplace — Codex expects .agents/plugins/marketplace.json
		r.GET("/api/skills/serve/codex/.agents/plugins/marketplace.json", lib.ChainMiddlewares(h.codexMarketplace, guard, h.requireMarketplaceURL))
		// Codex marketplace git routes (Codex clones the marketplace URL itself)
		codexMktBase := "/api/skills/serve/codex"
		r.GET(codexMktBase+"/info/refs", lib.ChainMiddlewares(h.codexMarketplaceGit(), guard, h.requireMarketplaceURL))
		r.POST(codexMktBase+"/git-upload-pack", lib.ChainMiddlewares(h.codexMarketplaceGit(), guard, h.requireMarketplaceURL))

		// Git smart HTTP serving (shared by both Claude Code and Codex)
		for _, harness := range configstore.SkillHarnessNames {
			h.registerGitRoutes(r, harness, guard)
		}
	} else {
		logger.Warn("git binary not found — Claude Code / Codex marketplace routes disabled")
	}

	// OpenCode skills catalog. OpenCode downloads skills over plain HTTP, so unlike the
	// Claude Code and Codex marketplaces it does not need the git binary.
	r.GET(openCodeCatalogBase+"/index.json", lib.ChainMiddlewares(h.openCodeCatalog, guard, h.requireMarketplaceURL))
	r.GET(openCodeCatalogBase+"/{skill-name}/{filepath:*}", lib.ChainMiddlewares(h.openCodeSkillFile, guard, h.requireMarketplaceURL))

	// Generic download (always available, no git required)
	r.GET("/api/skills/serve/all/download.zip", lib.ChainMiddlewares(h.allSkillsZipDownload, guard))
	r.GET("/api/skills/serve/{skill-name}/download.zip", lib.ChainMiddlewares(h.genericZipDownload, guard))
	r.GET("/api/skills/serve/{skill-name}/files/{filepath:*}", lib.ChainMiddlewares(h.genericFileDownload, guard))
}

// pluginNamePrefix is prepended to all skill names when exposed as marketplace plugins.
const pluginNamePrefix = "bifrost-"

// allSkillsPluginName is the name of the bundled "all skills" plugin.
const allSkillsPluginName = pluginNamePrefix + "all-skills"

// ============================================================================
// Marketplace JSON generation
// ============================================================================

// claudeCodeMarketplace generates GET /api/skills/serve/claude-code/.claude-plugin/marketplace.json
func (h *SkillsServingHandler) claudeCodeMarketplace(ctx *fasthttp.RequestCtx) {
	marketplaceJSON, err := h.buildClaudeCodeMarketplaceJSON(ctx)
	if err != nil {
		return // error already sent
	}
	ctx.SetContentType("application/json")
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.SetBody(marketplaceJSON)
}

// buildClaudeCodeMarketplaceJSON builds the Claude marketplace JSON bytes.
func (h *SkillsServingHandler) buildClaudeCodeMarketplaceJSON(ctx *fasthttp.RequestCtx) ([]byte, error) {
	baseURL := h.config.GetSkillsExternalClientURL()
	if baseURL == "" {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "skills marketplace disabled: configure skills_external_client_url")
		return nil, errors.New("skills marketplace disabled")
	}
	skills, err := h.listAllSkills(ctx, false)
	if err != nil {
		return nil, err
	}

	allSkillsVersion := "0.0.0"
	if len(skills) > 0 {
		versionCtx, cancel := skillsServingWorkContext()
		allSkillsVersion, err = h.store.GetAllSkillsVersion(versionCtx)
		cancel()
		if err != nil {
			logger.Error("all-skills: failed to get version: %v", err)
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to get all-skills version")
			return nil, err
		}
	}

	plugins := make([]map[string]any, 0, len(skills)+1)
	for _, skillSummary := range skills {
		plugins = append(plugins, map[string]any{
			"name":        pluginNamePrefix + skillSummary.Name,
			"description": skillSummary.Description,
			"version":     skillSummary.LatestVersion,
			"source": map[string]any{
				"source": "url",
				"url":    baseURL + "/api/skills/serve/claude-code/plugins/" + pluginNamePrefix + skillSummary.Name,
			},
		})
	}
	// Bundled "all skills" plugin
	if len(skills) > 0 {
		plugins = append(plugins, map[string]any{
			"name":        allSkillsPluginName,
			"description": "All Bifrost skills bundled in a single plugin.",
			"version":     allSkillsVersion,
			"source": map[string]any{
				"source": "url",
				"url":    baseURL + "/api/skills/serve/claude-code/plugins/" + allSkillsPluginName,
			},
		})
	}

	result := map[string]any{
		"name": "bifrost-skills",
		"owner": map[string]any{
			"name": "Bifrost Gateway",
		},
		"plugins": plugins,
	}

	return json.MarshalIndent(result, "", "  ")
}

// codexMarketplace generates GET /api/skills/serve/codex/.codex-plugin/marketplace.json
func (h *SkillsServingHandler) codexMarketplace(ctx *fasthttp.RequestCtx) {
	marketplaceJSON, err := h.buildCodexMarketplaceJSON(ctx)
	if err != nil {
		return // error already sent
	}
	ctx.SetContentType("application/json")
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.SetBody(marketplaceJSON)
}

// buildCodexMarketplaceJSON builds the Codex marketplace JSON bytes.
// Shared by both the plain HTTP endpoint and the git-clone endpoint.
func (h *SkillsServingHandler) buildCodexMarketplaceJSON(ctx *fasthttp.RequestCtx) ([]byte, error) {
	baseURL := h.config.GetSkillsExternalClientURL()
	if baseURL == "" {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "skills marketplace disabled: configure skills_external_client_url")
		return nil, errors.New("skills marketplace disabled")
	}
	skills, err := h.listAllSkills(ctx, false)
	if err != nil {
		return nil, err
	}

	allSkillsVersion := "0.0.0"
	if len(skills) > 0 {
		versionCtx, cancel := skillsServingWorkContext()
		allSkillsVersion, err = h.store.GetAllSkillsVersion(versionCtx)
		cancel()
		if err != nil {
			logger.Error("all-skills: failed to get version: %v", err)
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to get all-skills version")
			return nil, err
		}
	}

	plugins := make([]map[string]any, 0, len(skills)+1)
	for _, skillSummary := range skills {
		plugins = append(plugins, map[string]any{
			"name":        pluginNamePrefix + skillSummary.Name,
			"description": skillSummary.Description,
			"version":     skillSummary.LatestVersion,
			"source": map[string]any{
				"source": "url",
				"url":    baseURL + "/api/skills/serve/codex/plugins/" + pluginNamePrefix + skillSummary.Name,
			},
			"policy": map[string]any{
				"installation":   "AVAILABLE",
				"authentication": "ON_INSTALL",
			},
			"category": "Productivity",
		})
	}
	// Bundled "all skills" plugin
	if len(skills) > 0 {
		plugins = append(plugins, map[string]any{
			"name":        allSkillsPluginName,
			"description": "All Bifrost skills bundled in a single plugin.",
			"version":     allSkillsVersion,
			"source": map[string]any{
				"source": "url",
				"url":    baseURL + "/api/skills/serve/codex/plugins/" + allSkillsPluginName,
			},
			"policy": map[string]any{
				"installation":   "AVAILABLE",
				"authentication": "ON_INSTALL",
			},
			"category": "Productivity",
		})
	}

	result := map[string]any{
		"name": "bifrost-skills",
		"interface": map[string]any{
			"displayName": "Bifrost Skills",
		},
		"plugins": plugins,
	}

	return json.MarshalIndent(result, "", "  ")
}

// ============================================================================
// OpenCode skills catalog
// ============================================================================

// openCodeCatalogBase is the skills source URL path OpenCode is configured with. OpenCode reads
// <base>/index.json and downloads each listed file from <base>/<skill-name>/<file>
// (https://opencode.ai/docs/skills/).
const openCodeCatalogBase = "/api/skills/serve/opencode"

// openCodeCatalog is the index.json of an OpenCode skills catalog.
type openCodeCatalog struct {
	Skills []openCodeCatalogSkill `json:"skills"`
}

// openCodeCatalogSkill is one catalog entry. OpenCode caches a skill's files and downloads them
// again only when Version changes.
type openCodeCatalogSkill struct {
	Name    string   `json:"name"`
	Version string   `json:"version"`
	Files   []string `json:"files"`
}

// openCodeURLSchemePattern matches a path that a URL parser reads as an absolute URL
// ("notes:v2.md"), which OpenCode refuses to download.
var openCodeURLSchemePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// openCodeCatalog serves GET /api/skills/serve/opencode/index.json.
func (h *SkillsServingHandler) openCodeCatalog(ctx *fasthttp.RequestCtx) {
	skills, err := h.listAllSkills(ctx, true)
	if err != nil {
		return // error already sent
	}
	catalogJSON, err := json.MarshalIndent(buildOpenCodeCatalog(skills), "", "  ")
	if err != nil {
		logger.Error("opencode catalog: failed to marshal index: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to build skills catalog")
		return
	}
	ctx.SetContentType("application/json")
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.SetBody(catalogJSON)
}

// buildOpenCodeCatalog lists every served skill under its own name with its composed SKILL.md
// and attached files. OpenCode skips a whole skill when one of its files cannot be downloaded,
// so a file OpenCode could not fetch under its own path is left out and logged instead.
func buildOpenCodeCatalog(skills []tables.TableSkill) openCodeCatalog {
	catalog := openCodeCatalog{Skills: make([]openCodeCatalogSkill, 0, len(skills))}
	for i := range skills {
		skill := &skills[i]
		files := make([]string, 0, len(skill.Files)+1)
		files = append(files, "SKILL.md")
		for j := range skill.Files {
			filePath := skill.Files[j].NormalizedPath()
			if filePath == "SKILL.md" {
				// The composed SKILL.md is served under this path.
				continue
			}
			if !isOpenCodeCatalogPath(filePath) {
				logger.Warn("opencode catalog: skill %s: leaving out file %q, which OpenCode cannot download under its own path", skill.Name, filePath)
				continue
			}
			files = append(files, filePath)
		}
		catalog.Skills = append(catalog.Skills, openCodeCatalogSkill{Name: skill.Name, Version: skill.LatestVersion, Files: files})
	}
	return catalog
}

// isOpenCodeCatalogPath reports whether OpenCode can download a stored skill file path from the
// catalog and save it under the same path. OpenCode resolves each listed path as a URL relative
// to the skill's catalog URL: it refuses a path with "?" or "#" or one that parses as an absolute
// URL, a URL parser drops tabs and newlines, and a "%" escape reaches Bifrost decoded, naming a
// different file. Stored paths are already relative, with no empty, "." or ".." segments.
func isOpenCodeCatalogPath(filePath string) bool {
	if strings.ContainsAny(filePath, "%?#") || openCodeURLSchemePattern.MatchString(filePath) {
		return false
	}
	for _, r := range filePath {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// openCodeSkillFile serves GET /api/skills/serve/opencode/{skill-name}/{filepath:*}: the composed
// SKILL.md, or a file attached to the skill's served version.
func (h *SkillsServingHandler) openCodeSkillFile(ctx *fasthttp.RequestCtx) {
	skill, ok := h.lookupSkillByPathParam(ctx)
	if !ok {
		return
	}
	filePath, ok := decodeStringPathParam(ctx, "filepath", "file path")
	if !ok {
		return
	}
	if filePath == "SKILL.md" {
		ctx.SetContentType("text/markdown; charset=utf-8")
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBodyString(composeSkillMD(skill))
		return
	}
	h.serveSkillFileAtPath(ctx, skill, filePath)
}

// ============================================================================
// Git repository abstraction
// ============================================================================

// GitRepoFile represents a single file to include in a generated git repository.
type GitRepoFile struct {
	Path    string // relative path within the repo (e.g. ".claude-plugin/plugin.json")
	Content []byte
}

// GitRepoSpec describes the full contents of a git repository to be built.
// All git serving paths (plugin install, marketplace clone) produce a
// GitRepoSpec and then feed it through the same buildGitRepo → serveGitRepo
// pipeline.
type GitRepoSpec struct {
	Files []GitRepoFile
	Label string // human-readable label for error logs (e.g. skill name)
}

// buildGitRepo creates an in-memory bare git repository from a GitRepoSpec.
func buildGitRepo(spec *GitRepoSpec) (*memory.Storage, error) {
	storage := memory.NewStorage()
	wt := memfs.New()
	repo, err := git.Init(storage, wt)
	if err != nil {
		return nil, fmt.Errorf("git init: %w", err)
	}

	headRef := plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName("main"))
	err = storage.SetReference(headRef)
	if err != nil {
		return nil, fmt.Errorf("set HEAD: %w", err)
	}

	for _, f := range spec.Files {
		if err := writeBillyFile(wt, f.Path, f.Content); err != nil {
			return nil, fmt.Errorf("write %s: %w", f.Path, err)
		}
	}

	w, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("get worktree: %w", err)
	}
	if _, err := w.Add("."); err != nil {
		return nil, fmt.Errorf("stage files: %w", err)
	}
	// Use a fixed epoch so the same skill data always produces the same commit
	// hash. Git clone does GET /info/refs then POST /git-upload-pack as two
	// independent requests — if the commit hash changes between them (e.g. from
	// time.Now()), the client's "want" hash won't exist in the second repo and
	// git upload-pack fails with "not our ref".
	_, err = w.Commit("serve "+spec.Label, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Bifrost Gateway",
			Email: "bifrost@getbifrost.ai",
			When:  time.Unix(0, 0),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return storage, nil
}

// ============================================================================
// Git repo spec assemblers
// ============================================================================

// assemblePluginRepoSpec builds a GitRepoSpec for a single skill plugin.
// Layout:
//
//	.<harness>-plugin/plugin.json
//	skills/<skill-name>/SKILL.md
//	skills/<skill-name>/<file-path>...
func (h *SkillsServingHandler) assemblePluginRepoSpec(ctx context.Context, skill *tables.TableSkill, harness string) (*GitRepoSpec, error) {
	var files []GitRepoFile
	var totalSize int64
	addRepoFile := func(repoFile GitRepoFile) error {
		totalSize += int64(len(repoFile.Content))
		if totalSize > maxSkillGitRepoSize {
			return fmt.Errorf("skill repo exceeds %d MB size limit", maxSkillGitRepoSize/(1024*1024))
		}
		files = append(files, repoFile)
		return nil
	}

	// Plugin manifest
	manifestDir := manifestDirName(harness)
	manifestJSON, err := json.MarshalIndent(buildPluginManifest(skill, harness), "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal plugin.json: %w", err)
	}
	if err := addRepoFile(GitRepoFile{Path: path.Join(manifestDir, "plugin.json"), Content: manifestJSON}); err != nil {
		return nil, err
	}

	// SKILL.md
	if err := addRepoFile(GitRepoFile{
		Path:    path.Join("skills", skill.Name, "SKILL.md"),
		Content: []byte(composeSkillMD(skill)),
	}); err != nil {
		return nil, err
	}

	// Attached files
	for i := range skill.Files {
		file := &skill.Files[i]
		data, err := fetchFileContentForArchive(ctx, file, h.objectStore)
		if err != nil {
			logger.Error("skill %s: repo spec: failed to fetch file %s: %v", skill.Name, file.Path, err)
			continue
		}
		if err := addRepoFile(GitRepoFile{
			Path:    path.Join("skills", buildSkillFilePath(skill.Name, file)),
			Content: data,
		}); err != nil {
			return nil, err
		}
	}

	return &GitRepoSpec{Files: files, Label: skill.Name + " " + skill.LatestVersion}, nil
}

// assembleAllSkillsRepoSpec builds a GitRepoSpec bundling every skill into one plugin.
// Layout:
//
//	.<harness>-plugin/plugin.json
//	skills/<skill-name>/SKILL.md   (for each skill)
//	skills/<skill-name>/<files>... (for each skill)
func (h *SkillsServingHandler) assembleAllSkillsRepoSpec(ctx context.Context, harness string) (*GitRepoSpec, error) {
	skills, _, err := h.store.ListSkills(ctx, configstore.SkillListQueryParams{Limit: 10000, SortBy: "name", Order: "asc"})
	if err != nil {
		return nil, fmt.Errorf("list skills: %w", err)
	}
	version, err := h.store.GetAllSkillsVersion(ctx)
	if err != nil {
		return nil, fmt.Errorf("get all-skills version: %w", err)
	}

	var repoFiles []GitRepoFile
	var totalSize int64
	addRepoFile := func(repoFile GitRepoFile) error {
		totalSize += int64(len(repoFile.Content))
		if totalSize > maxSkillGitRepoSize {
			return fmt.Errorf("all-skills repo exceeds %d MB size limit", maxSkillGitRepoSize/(1024*1024))
		}
		repoFiles = append(repoFiles, repoFile)
		return nil
	}

	// Plugin manifest — reuse buildPluginManifest with a synthetic skill record
	allSkillsSkill := &tables.TableSkill{
		Name:          strings.TrimPrefix(allSkillsPluginName, pluginNamePrefix),
		Description:   "All Bifrost skills bundled in a single plugin.",
		LatestVersion: version,
	}
	manifestDir := manifestDirName(harness)
	manifestJSON, _ := json.MarshalIndent(buildPluginManifest(allSkillsSkill, harness), "", "  ")
	if err := addRepoFile(GitRepoFile{Path: path.Join(manifestDir, "plugin.json"), Content: manifestJSON}); err != nil {
		return nil, err
	}

	// Each skill's SKILL.md + files
	for i := range skills {
		// Fetch full skill with blob data
		full, err := h.store.GetSkillByName(ctx, skills[i].Name)
		if err != nil {
			logger.Error("all-skills: failed to get skill %s: %v", skills[i].Name, err)
			continue
		}
		if err := addRepoFile(GitRepoFile{
			Path:    path.Join("skills", full.Name, "SKILL.md"),
			Content: []byte(composeSkillMD(full)),
		}); err != nil {
			return nil, err
		}
		for j := range full.Files {
			file := &full.Files[j]
			data, err := fetchFileContentForArchive(ctx, file, h.objectStore)
			if err != nil {
				logger.Error("all-skills: failed to fetch file %s/%s: %v", full.Name, file.Path, err)
				continue
			}
			if err := addRepoFile(GitRepoFile{
				Path:    path.Join("skills", buildSkillFilePath(full.Name, file)),
				Content: data,
			}); err != nil {
				return nil, err
			}
		}
	}

	return &GitRepoSpec{Files: repoFiles, Label: "all-skills"}, nil
}

// assembleMarketplaceRepoSpec builds a GitRepoSpec for a marketplace git repo.
// Claude Code: .claude-plugin/marketplace.json
// Codex:       .agents/plugins/marketplace.json
func assembleMarketplaceRepoSpec(marketplaceJSON []byte, harness string) *GitRepoSpec {
	var manifestPath string
	switch harness {
	case "codex":
		manifestPath = ".agents/plugins/marketplace.json"
	default:
		manifestPath = path.Join(manifestDirName(harness), "marketplace.json")
	}
	return &GitRepoSpec{
		Files: []GitRepoFile{
			{Path: manifestPath, Content: marketplaceJSON},
		},
		Label: harness + "-marketplace",
	}
}

// ============================================================================
// Git smart HTTP serving via direct git upload-pack
// ============================================================================

// registerGitRoutes registers Git smart HTTP routes for a given harness, behind guard.
func (h *SkillsServingHandler) registerGitRoutes(r *router.Router, harness string, guard schemas.BifrostHTTPMiddleware) {
	base := "/api/skills/serve/" + harness + "/plugins/{skill-name}"
	r.GET(base+"/info/refs", lib.ChainMiddlewares(h.servePluginGit(harness), guard, h.requireMarketplaceURL))
	r.POST(base+"/git-upload-pack", lib.ChainMiddlewares(h.servePluginGit(harness), guard, h.requireMarketplaceURL))
}

// servePluginGit handles git smart HTTP for per-plugin repos.
// Plugin names in the URL are prefixed with "bifrost-". The special name
// "bifrost-all-skills" serves a bundled repo containing every skill.
func (h *SkillsServingHandler) servePluginGit(harness string) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		rawName := ""
		if val := ctx.UserValue("skill-name"); val != nil {
			rawName, _ = val.(string)
		}
		if rawName == "" {
			SendError(ctx, fasthttp.StatusBadRequest, "skill name is required")
			return
		}

		repoBase := "/api/skills/serve/" + harness + "/plugins/" + rawName

		repoCtx, cancel := skillsServingWorkContext()
		defer cancel()

		version, ok := h.corpusVersion(ctx, repoCtx)
		if !ok {
			return
		}

		// Handle the bundled "all skills" plugin.
		if rawName == allSkillsPluginName {
			h.serveGitRepo(ctx, repoBase, repoBase, version, "all-skills", func() (*GitRepoSpec, error) {
				return h.assembleAllSkillsRepoSpec(repoCtx, harness)
			})
			return
		}

		// Strip the "bifrost-" prefix to look up the actual skill name.
		skillName := strings.TrimPrefix(rawName, pluginNamePrefix)
		h.serveGitRepo(ctx, repoBase, repoBase, version, skillName, func() (*GitRepoSpec, error) {
			skill, err := h.store.GetSkillByName(repoCtx, skillName)
			if err != nil {
				return nil, err
			}
			return h.assemblePluginRepoSpec(repoCtx, skill, harness)
		})
	}
}

// corpusVersion returns the repository-level all-skills version, which every
// skill create, update, shift and delete bumps. It is the cache fingerprint for
// every served git repository: a change anywhere in the corpus changes it.
func (h *SkillsServingHandler) corpusVersion(ctx *fasthttp.RequestCtx, workCtx context.Context) (string, bool) {
	version, err := h.store.GetAllSkillsVersion(workCtx)
	if err != nil {
		logger.Error("failed to get all-skills version: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to prepare git repository")
		return "", false
	}
	return version, true
}

// claudeCodeMarketplaceGit serves the Claude marketplace as a git repository.
// Claude Desktop and Cowork clone this URL and read .claude-plugin/marketplace.json.
func (h *SkillsServingHandler) claudeCodeMarketplaceGit() fasthttp.RequestHandler {
	repoBase := "/api/skills/serve/claude-code.git"
	return func(ctx *fasthttp.RequestCtx) {
		marketplaceJSON, err := h.buildClaudeCodeMarketplaceJSON(ctx)
		if err != nil {
			return // error already sent
		}

		spec := assembleMarketplaceRepoSpec(marketplaceJSON, "claude-code")
		h.serveMarketplaceGitRepo(ctx, spec, repoBase, marketplaceJSON)
	}
}

// codexMarketplaceGit returns a handler that serves the Codex marketplace as a
// git repo. Codex clones the marketplace URL itself.
func (h *SkillsServingHandler) codexMarketplaceGit() fasthttp.RequestHandler {
	repoBase := "/api/skills/serve/codex"
	return func(ctx *fasthttp.RequestCtx) {
		marketplaceJSON, err := h.buildCodexMarketplaceJSON(ctx)
		if err != nil {
			return // error already sent
		}

		spec := assembleMarketplaceRepoSpec(marketplaceJSON, "codex")
		h.serveMarketplaceGitRepo(ctx, spec, repoBase, marketplaceJSON)
	}
}

// serveMarketplaceGitRepo serves an already-assembled marketplace spec. The
// manifest embeds the configured base URL, so the cache key carries a digest of
// the manifest bytes; the corpus version is the fingerprint like elsewhere.
func (h *SkillsServingHandler) serveMarketplaceGitRepo(ctx *fasthttp.RequestCtx, spec *GitRepoSpec, repoBase string, marketplaceJSON []byte) {
	workCtx, cancel := skillsServingWorkContext()
	defer cancel()
	version, ok := h.corpusVersion(ctx, workCtx)
	if !ok {
		return
	}
	digest := sha256.Sum256(marketplaceJSON)
	cacheKey := repoBase + "#" + hex.EncodeToString(digest[:])
	h.serveGitRepo(ctx, repoBase, cacheKey, version, spec.Label, func() (*GitRepoSpec, error) { return spec, nil })
}

// skillsCorpusServeConcurrency caps how many corpus-serving requests (git
// smart HTTP and the all-skills zip) run at once. These routes are public and
// each one walks the whole skill corpus, forks git, or streams every file, so
// the cap is what keeps a burst of anonymous requests from monopolising CPU,
// temp disk and process forks. Requests beyond the cap are answered with 503
// and Retry-After instead of queueing.
const skillsCorpusServeConcurrency = 4

var skillsCorpusServeGate = make(chan struct{}, skillsCorpusServeConcurrency)

// acquireSkillsCorpusServeSlot takes a slot in skillsCorpusServeGate without
// waiting. When the gate is full it writes the 503 and returns ok=false; the
// caller must return without touching the response further.
func acquireSkillsCorpusServeSlot(ctx *fasthttp.RequestCtx) (release func(), ok bool) {
	select {
	case skillsCorpusServeGate <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-skillsCorpusServeGate }) }, true
	default:
		SendError(ctx, fasthttp.StatusServiceUnavailable, "skills serving is busy, retry shortly")
		ctx.Response.Header.Set("Retry-After", "1")
		return nil, false
	}
}

// skillsGitRepoCacheTTL bounds how long an exported bare repository is reused
// while the corpus version is unchanged. The version catches every change made
// through the store; the TTL is the safety net for anything it does not.
const skillsGitRepoCacheTTL = time.Minute

// exportBareRepo is the export step serveGitRepo runs on a cache miss; tests
// swap it to count exports.
var exportBareRepo = exportToTempBareRepo

// skillsGitRepoCache keeps the exported bare repositories git upload-pack runs
// against, keyed by repository, so repeated fetches of an unchanged corpus
// reuse one export instead of rebuilding the object graph and a temp directory
// per request. All entries share one fingerprint (the corpus version); when it
// changes every entry is dropped. A dropped entry's directory is removed once
// no in-flight request is still serving from it.
type skillsGitRepoCache struct {
	mu      sync.Mutex
	version string
	entries map[string]*skillsGitRepoCacheEntry
}

type skillsGitRepoCacheEntry struct {
	dir     string
	err     error
	builtAt time.Time
	refs    int
	waiters int
	dropped bool
	ready   chan struct{} // closed once dir/err are set
}

func newSkillsGitRepoCache() *skillsGitRepoCache {
	return &skillsGitRepoCache{entries: make(map[string]*skillsGitRepoCacheEntry)}
}

// acquire returns the directory of the bare repo for key, building it with
// build on a miss. The returned release must be called once the request has
// finished reading the directory. A miss publishes a placeholder entry under
// the lock and then builds with the lock released, so a slow export of one
// repository never holds up cached repositories or the release of finished
// requests; concurrent misses for the same key wait on the placeholder's ready
// channel and share the one build instead of exporting again. A build that
// completes after its entry was dropped (version change, purge) is removed
// once no waiter is left to read it.
func (c *skillsGitRepoCache) acquire(key, version string, build func() (string, error)) (string, func(), error) {
	c.mu.Lock()
	if c.version != version {
		for k, entry := range c.entries {
			c.dropLocked(k, entry)
		}
		c.version = version
	}
	entry := c.entries[key]
	if entry != nil && entry.isBuilt() && time.Since(entry.builtAt) >= skillsGitRepoCacheTTL {
		c.dropLocked(key, entry)
		entry = nil
	}
	if entry == nil {
		entry = &skillsGitRepoCacheEntry{ready: make(chan struct{})}
		c.entries[key] = entry
		c.mu.Unlock()
		dir, err := c.runBuild(key, entry, build)
		c.mu.Lock()
		entry.dir, entry.err, entry.builtAt = dir, err, time.Now()
		close(entry.ready)
		if err != nil {
			if c.entries[key] == entry {
				delete(c.entries, key)
			}
			c.mu.Unlock()
			return "", nil, err
		}
		if entry.dropped && entry.waiters == 0 {
			c.mu.Unlock()
			os.RemoveAll(dir)
			return "", nil, errSkillsGitRepoDropped
		}
	} else {
		entry.waiters++
		c.mu.Unlock()
		<-entry.ready
		c.mu.Lock()
		entry.waiters--
		if entry.err != nil {
			c.mu.Unlock()
			return "", nil, entry.err
		}
	}
	entry.refs++
	c.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			entry.refs--
			if entry.dropped && entry.refs == 0 && entry.waiters == 0 {
				os.RemoveAll(entry.dir)
			}
		})
	}
	return entry.dir, release, nil
}

// runBuild runs build for a placeholder entry with the lock released. A panic
// inside build must not strand the placeholder: waiters would block on ready
// forever, each holding a corpus-gate slot, so on panic the entry is failed
// (ready closed, placeholder removed) before the panic propagates to the
// request's recovery middleware. The next request for the key builds afresh.
func (c *skillsGitRepoCache) runBuild(key string, entry *skillsGitRepoCacheEntry, build func() (string, error)) (dir string, err error) {
	defer func() {
		if r := recover(); r != nil {
			c.mu.Lock()
			entry.err = fmt.Errorf("skills git repository build panicked: %v", r)
			close(entry.ready)
			if c.entries[key] == entry {
				delete(c.entries, key)
			}
			c.mu.Unlock()
			panic(r)
		}
	}()
	return build()
}

// errSkillsGitRepoDropped is returned to the builder of an entry that was
// dropped while it was still building and that nobody is waiting for; the
// caller retries through the normal miss path with the current version.
var errSkillsGitRepoDropped = errors.New("skills git repository was superseded while it was being built")

// isBuilt reports whether the entry's build has finished (successfully or not).
func (e *skillsGitRepoCacheEntry) isBuilt() bool {
	select {
	case <-e.ready:
		return true
	default:
		return false
	}
}

// dropLocked forgets an entry and removes its directory unless a request is
// still serving from it or still building it, in which case the last reader
// (or the builder, when no reader is waiting) removes it.
func (c *skillsGitRepoCache) dropLocked(key string, entry *skillsGitRepoCacheEntry) {
	delete(c.entries, key)
	entry.dropped = true
	if entry.isBuilt() && entry.err == nil && entry.refs == 0 && entry.waiters == 0 {
		os.RemoveAll(entry.dir)
	}
}

// purge removes every cached directory immediately, in-flight or not; an
// entry still building is removed by its builder once the build finishes.
func (c *skillsGitRepoCache) purge() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		delete(c.entries, key)
		entry.dropped = true
		if entry.isBuilt() && entry.err == nil {
			os.RemoveAll(entry.dir)
		}
	}
}

// serveGitRepo serves a git repository via direct git upload-pack calls
// (inspired by go-git-http pattern; no CGI layer). The bare repo comes from the
// cache keyed by cacheKey and fingerprinted by version; assemble runs only on a
// miss. A configstore.ErrNotFound from assemble is a 404.
func (h *SkillsServingHandler) serveGitRepo(ctx *fasthttp.RequestCtx, repoBase, cacheKey, version, label string, assemble func() (*GitRepoSpec, error)) {
	releaseSlot, ok := acquireSkillsCorpusServeSlot(ctx)
	if !ok {
		return
	}
	defer releaseSlot()

	buildRepo := func() (string, error) {
		spec, err := assemble()
		if err != nil {
			return "", err
		}
		storage, err := buildGitRepo(spec)
		if err != nil {
			return "", fmt.Errorf("build git repo: %w", err)
		}
		return exportBareRepo(storage)
	}
	repoDir, releaseRepo, err := h.gitRepos.acquire(cacheKey, version, buildRepo)
	if errors.Is(err, errSkillsGitRepoDropped) {
		repoDir, releaseRepo, err = h.gitRepos.acquire(cacheKey, version, buildRepo)
	}
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("skill %q not found", label))
			return
		}
		logger.Error("%s: failed to prepare git repository: %v", label, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to prepare git repository")
		return
	}
	defer releaseRepo()

	pathInfo := strings.TrimPrefix(string(ctx.Path()), repoBase)
	if strings.HasSuffix(pathInfo, "/info/refs") {
		serveInfoRefs(ctx, repoDir, label)
	} else if strings.HasSuffix(pathInfo, "/git-upload-pack") {
		serveUploadPack(ctx, repoDir, label)
	} else {
		SendError(ctx, fasthttp.StatusNotFound, "unknown git endpoint")
	}
}

// serveInfoRefs handles GET /info/refs?service=git-upload-pack by running
// `git upload-pack --stateless-rpc --advertise-refs` and wrapping the output
// in the git smart HTTP advertisement format.
func serveInfoRefs(ctx *fasthttp.RequestCtx, repoDir, label string) {
	serviceName := string(ctx.QueryArgs().Peek("service"))
	if serviceName == "" {
		serviceName = "git-upload-pack"
	}

	// Only upload-pack is supported (read-only serving).
	if serviceName != "git-upload-pack" {
		SendError(ctx, fasthttp.StatusForbidden, "service not available")
		return
	}

	// Bound the git process so a stalled upload-pack cannot hang the worker.
	// Never derive from the RequestCtx: see skillsServingWorkContext.
	cmdCtx, cancel := skillsServingWorkContext()
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, gitBinaryPath, "upload-pack", "--stateless-rpc", "--advertise-refs", ".") //nolint:gosec // gitBinaryPath is from exec.LookPath
	cmd.Dir = repoDir

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		logger.Error("%s: git upload-pack --advertise-refs failed: %v, stderr: %s", label, err, stderr.String())
		SendError(ctx, fasthttp.StatusInternalServerError, "git info/refs failed")
		return
	}

	ctx.Response.Header.Set("Cache-Control", "no-cache")
	ctx.SetContentType(fmt.Sprintf("application/x-%s-advertisement", serviceName))
	ctx.SetStatusCode(fasthttp.StatusOK)

	// Write pkt-line service announcement header, then the advertised refs.
	ctx.Write(pktLine("# service=" + serviceName + "\n")) //nolint:errcheck
	ctx.Write(pktFlush())                                 //nolint:errcheck
	ctx.Write(stdout.Bytes())                             //nolint:errcheck
}

// serveUploadPack handles POST /git-upload-pack by piping the request body
// into `git upload-pack --stateless-rpc` and streaming the output back.
func serveUploadPack(ctx *fasthttp.RequestCtx, repoDir, label string) {
	// Bound the git process so a stalled upload-pack cannot hang the worker.
	// Never derive from the RequestCtx: see skillsServingWorkContext.
	cmdCtx, cancel := skillsServingWorkContext()
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, gitBinaryPath, "upload-pack", "--stateless-rpc", ".") //nolint:gosec // gitBinaryPath is from exec.LookPath
	cmd.Dir = repoDir
	cmd.Stdin = bytes.NewReader(ctx.PostBody())

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		logger.Error("%s: git upload-pack failed: %v, stderr: %s", label, err, stderr.String())
		SendError(ctx, fasthttp.StatusInternalServerError, "git upload-pack failed")
		return
	}

	ctx.Response.Header.Set("Cache-Control", "no-cache")
	ctx.SetContentType("application/x-git-upload-pack-result")
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.SetBody(stdout.Bytes())
}

// pktLine encodes a string as a git pkt-line (4-hex-digit length prefix + data).
func pktLine(s string) []byte {
	return []byte(fmt.Sprintf("%04x%s", len(s)+4, s))
}

// pktFlush returns the git pkt-line flush packet.
func pktFlush() []byte {
	return []byte("0000")
}

// exportToTempBareRepo exports an in-memory go-git storage to a temporary bare
// git repository on disk, suitable for use with `git http-backend`.
func exportToTempBareRepo(memStorage *memory.Storage) (string, error) {
	tempDir, err := os.MkdirTemp("", "bifrost-skill-*")
	if err != nil {
		return "", fmt.Errorf("create temp dir: %w", err)
	}

	// Create a bare repo on disk.
	fs := osfs.New(tempDir)
	dot, err := fs.Chroot(".")
	if err != nil {
		os.RemoveAll(tempDir)
		return "", fmt.Errorf("chroot: %w", err)
	}
	diskStorage := filesystem.NewStorage(dot, cache.NewObjectLRUDefault())

	if err := diskStorage.Init(); err != nil {
		os.RemoveAll(tempDir)
		return "", fmt.Errorf("init bare repo: %w", err)
	}

	// Copy all objects from memory to disk storage.
	for _, objType := range []plumbing.ObjectType{plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject} {
		iter, err := memStorage.IterEncodedObjects(objType)
		if err != nil {
			continue
		}
		if err := iter.ForEach(func(obj plumbing.EncodedObject) error {
			_, err := diskStorage.SetEncodedObject(obj)
			return err
		}); err != nil {
			os.RemoveAll(tempDir)
			return "", fmt.Errorf("copy %s objects: %w", objType, err)
		}
	}

	// Copy all references from memory to disk storage.
	refIter, err := memStorage.IterReferences()
	if err == nil {
		if err := refIter.ForEach(func(ref *plumbing.Reference) error {
			return diskStorage.SetReference(ref)
		}); err != nil {
			os.RemoveAll(tempDir)
			return "", fmt.Errorf("copy references: %w", err)
		}
	}

	// Also copy HEAD.
	head, err := memStorage.Reference(plumbing.HEAD)
	if err == nil {
		if err := diskStorage.SetReference(head); err != nil {
			os.RemoveAll(tempDir)
			return "", fmt.Errorf("copy HEAD: %w", err)
		}
	}

	return tempDir, nil
}

// writeBillyFile writes data to a file in a billy in-memory filesystem,
// creating parent directories as needed.
func writeBillyFile(fs billy.Filesystem, filePath string, data []byte) error {
	dir := path.Dir(filePath)
	if dir != "." && dir != "/" {
		if err := fs.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	f, err := fs.Create(filePath)
	if err != nil {
		return fmt.Errorf("create %s: %w", filePath, err)
	}
	defer f.Close()
	_, err = f.Write(data)
	if err != nil {
		return fmt.Errorf("write %s: %w", filePath, err)
	}
	return nil
}

// ============================================================================
// Plugin manifest generation
// ============================================================================

// manifestDirName returns the plugin manifest directory name for a harness.
// Claude Code uses ".claude-plugin", Codex uses ".codex-plugin".
func manifestDirName(harness string) string {
	switch harness {
	case "claude-code":
		return ".claude-plugin"
	case "codex":
		return ".codex-plugin"
	default:
		return "." + harness + "-plugin"
	}
}

// buildPluginManifest creates the plugin.json for a given harness.
func buildPluginManifest(skill *tables.TableSkill, harness string) map[string]any {
	manifest := map[string]any{
		"name":        pluginNamePrefix + skill.Name,
		"description": skill.Description,
		"version":     skill.LatestVersion,
	}
	if harness == "codex" {
		// Format name for display: replace hyphens with spaces, title case
		displayName := strings.ReplaceAll(skill.Name, "-", " ")
		displayName = cases.Title(language.English).String(displayName) // simple title case is fine here
		manifest["interface"] = map[string]any{
			"displayName":      displayName,
			"shortDescription": skill.Description,
			"category":         "Productivity",
		}
	}
	return manifest
}

// ============================================================================
// SKILL.md composition
// ============================================================================

// composeSkillMD builds the full SKILL.md from DB fields:
// YAML frontmatter (standard fields → extra_frontmatter → metadata) + body.
func composeSkillMD(skill *tables.TableSkill) string {
	var b strings.Builder
	b.WriteString("---\n")

	// Standard fields first
	b.WriteString("name: ")
	b.WriteString(yamlScalar(skill.Name))
	b.WriteString("\n")

	b.WriteString("description: ")
	b.WriteString(yamlScalar(skill.Description))
	b.WriteString("\n")

	if skill.License != nil && *skill.License != "" {
		b.WriteString("license: ")
		b.WriteString(yamlScalar(*skill.License))
		b.WriteString("\n")
	}
	if skill.Compatibility != nil && *skill.Compatibility != "" {
		b.WriteString("compatibility: ")
		b.WriteString(yamlScalar(*skill.Compatibility))
		b.WriteString("\n")
	}
	if skill.AllowedTools != nil && *skill.AllowedTools != "" {
		b.WriteString("allowed-tools: ")
		b.WriteString(yamlScalar(*skill.AllowedTools))
		b.WriteString("\n")
	}

	// Extra frontmatter fields spread as top-level YAML keys
	// Sort keys for deterministic output
	if len(skill.ExtraFrontmatter) > 0 {
		extraKeys := make([]string, 0, len(skill.ExtraFrontmatter))
		for k := range skill.ExtraFrontmatter {
			if !configstore.IsSkillReservedFrontmatterField(k) {
				extraKeys = append(extraKeys, k)
			}
		}
		sort.Strings(extraKeys)
		for _, k := range extraKeys {
			writeYAMLKeyValue(&b, k, skill.ExtraFrontmatter[k], 0)
		}
	}

	// Metadata as nested block
	if len(skill.Metadata) > 0 {
		b.WriteString("metadata:\n")
		metaKeys := make([]string, 0, len(skill.Metadata))
		for k := range skill.Metadata {
			metaKeys = append(metaKeys, k)
		}
		sort.Strings(metaKeys)
		for _, k := range metaKeys {
			b.WriteString("  ")
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(yamlMetadataScalar(skill.Metadata[k]))
			b.WriteString("\n")
		}
	}

	b.WriteString("---\n")
	b.WriteString(skill.SkillMDBody)

	return b.String()
}

// yamlScalar returns a YAML-safe representation of a string value.
// Always quotes the value to prevent YAML parsers from reinterpreting
// strings that look like booleans, numbers, dates, or other scalars.
func yamlScalar(s string) string {
	if s == "" {
		return `""`
	}
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, "\n", `\n`)
	escaped = strings.ReplaceAll(escaped, "\r", `\r`)
	return `"` + escaped + `"`
}

func yamlMetadataScalar(s string) string {
	return s
}

// writeYAMLKeyValue writes a key-value pair to a YAML builder.
// Handles nested maps and slices with indentation.
func writeYAMLKeyValue(b *strings.Builder, key string, value any, indent int) {
	prefix := strings.Repeat("  ", indent)
	switch v := value.(type) {
	case map[string]any:
		b.WriteString(prefix)
		b.WriteString(key)
		b.WriteString(":\n")
		writeYAMLMapEntries(b, v, indent+1)
	case []any:
		b.WriteString(prefix)
		b.WriteString(key)
		b.WriteString(":\n")
		writeYAMLListItems(b, v, indent+1)
	default:
		b.WriteString(prefix)
		b.WriteString(key)
		b.WriteString(": ")
		switch val := value.(type) {
		case bool:
			if val {
				b.WriteString("true")
			} else {
				b.WriteString("false")
			}
		case float64:
			// JSON numbers unmarshal as float64
			if val == float64(int64(val)) {
				fmt.Fprintf(b, "%d", int64(val))
			} else {
				fmt.Fprintf(b, "%g", val)
			}
		case string:
			b.WriteString(yamlScalar(val))
		default:
			b.WriteString(yamlScalar(fmt.Sprintf("%v", value)))
		}
		b.WriteString("\n")
	}
}

func writeYAMLMapEntries(b *strings.Builder, values map[string]any, indent int) {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		writeYAMLKeyValue(b, k, values[k], indent)
	}
}

func writeYAMLListItems(b *strings.Builder, values []any, indent int) {
	prefix := strings.Repeat("  ", indent)
	for _, item := range values {
		switch elem := item.(type) {
		case map[string]any:
			b.WriteString(prefix)
			b.WriteString("-\n")
			writeYAMLMapEntries(b, elem, indent+1)
		case []any:
			b.WriteString(prefix)
			b.WriteString("-\n")
			writeYAMLListItems(b, elem, indent+1)
		default:
			b.WriteString(prefix)
			b.WriteString("- ")
			writeYAMLInlineValue(b, elem)
			b.WriteString("\n")
		}
	}
}

// writeYAMLInlineValue writes a scalar value inline (no key prefix, no newline).
// Used for scalar values inside arrays.
func writeYAMLInlineValue(b *strings.Builder, value any) {
	switch v := value.(type) {
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case float64:
		if v == float64(int64(v)) {
			fmt.Fprintf(b, "%d", int64(v))
		} else {
			fmt.Fprintf(b, "%g", v)
		}
	case string:
		b.WriteString(yamlScalar(v))
	default:
		b.WriteString(yamlScalar(fmt.Sprintf("%v", value)))
	}
}

// ============================================================================
// Individual file serving
// ============================================================================

// genericFileDownload serves GET /api/skills/serve/{skill-name}/files/{filepath:*}
func (h *SkillsServingHandler) genericFileDownload(ctx *fasthttp.RequestCtx) {
	h.doServeFileContent(ctx)
}

func (h *SkillsServingHandler) doServeFileContent(ctx *fasthttp.RequestCtx) {
	skill, ok := h.lookupSkillByPathParam(ctx)
	if !ok {
		return
	}

	filePath, ok := decodeStringPathParam(ctx, "filepath", "file path")
	if !ok {
		return
	}

	h.serveSkillFileAtPath(ctx, skill, filePath)
}

// serveSkillFileAtPath serves the file attached at filePath to the skill's served version.
func (h *SkillsServingHandler) serveSkillFileAtPath(ctx *fasthttp.RequestCtx, skill *tables.TableSkill, filePath string) {
	for i := range skill.Files {
		if skill.Files[i].NormalizedPath() == filePath {
			serveSkillFile(ctx, &skill.Files[i], h.objectStore, skill.Name)
			return
		}
	}
	SendError(ctx, fasthttp.StatusNotFound, "file not found")
}

// serveSkillFile streams file content based on source type.
func serveSkillFile(ctx *fasthttp.RequestCtx, file *tables.TableSkillFile, objStore objectstore.ObjectStore, skillName string) {
	if file.MimeType != "" {
		ctx.SetContentType(file.MimeType)
	} else {
		ctx.SetContentType("application/octet-stream")
	}
	ctx.Response.Header.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, path.Base(file.Path)))

	switch file.SourceType {
	case tables.SkillSourceTypeURL:
		if file.SourceURL == nil || *file.SourceURL == "" {
			logger.Error("skill %s file %s: url source has no source_url", skillName, file.Path)
			SendError(ctx, fasthttp.StatusInternalServerError, "file source URL not configured")
			return
		}
		fetchCtx, cancel := skillsServingWorkContext()
		data, err := fetchURLSafe(fetchCtx, *file.SourceURL)
		cancel()
		if err != nil {
			logger.Error("skill %s file %s: failed to fetch from URL source %s", skillName, file.Path, lib.SkillSourceOrigin(*file.SourceURL))
			SendError(ctx, fasthttp.StatusBadGateway, "failed to fetch file from source URL")
			return
		}
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBody(data)

	case tables.SkillSourceTypeText, tables.SkillSourceTypeDataURL, tables.SkillSourceTypeUpload:
		fetchCtx, cancel := skillsServingWorkContext()
		data, err := fetchStoredFileContent(fetchCtx, file, objStore)
		cancel()
		if err != nil {
			logger.Error("skill %s file %s: failed to retrieve stored content: %v", skillName, file.Path, err)
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to retrieve file content")
			return
		}
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBody(data)

	default:
		SendError(ctx, fasthttp.StatusInternalServerError, "unsupported file source type")
	}
}

// fetchStoredFileContent retrieves file bytes from object storage or DB blob.
func fetchStoredFileContent(ctx context.Context, file *tables.TableSkillFile, objStore objectstore.ObjectStore) ([]byte, error) {
	// Try object storage first; fall back to DB blob if object store
	// fails (e.g. files created before object store was configured still
	// have their data in the blob table).
	if objStore != nil && file.StorageKey != nil && *file.StorageKey != "" {
		data, err := objStore.Get(ctx, *file.StorageKey)
		if err == nil {
			return data, nil
		}
		logger.Warn("object store get failed for key %s, falling back to blob: %v", *file.StorageKey, err)
	}
	// Fall back to DB blob
	if file.Blob != nil {
		return file.Blob.Data, nil
	}
	if file.BlobID != nil && *file.BlobID != "" {
		return nil, fmt.Errorf("blob_id set but blob data not preloaded (blob_id=%s)", *file.BlobID)
	}
	return nil, fmt.Errorf("no storage_key or blob_id available for file %s", file.Path)
}

// fetchFileContentForArchive retrieves file bytes for archive generation.
// Same logic as serveSkillFile but returns bytes instead of writing to response.
func fetchFileContentForArchive(ctx context.Context, file *tables.TableSkillFile, objStore objectstore.ObjectStore) ([]byte, error) {
	switch file.SourceType {
	case tables.SkillSourceTypeURL:
		if file.SourceURL == nil || *file.SourceURL == "" {
			return nil, fmt.Errorf("url source has no source_url")
		}
		data, err := fetchURLSafe(ctx, *file.SourceURL)
		if err != nil {
			// Archive handlers log this error. The fetch error may contain a URL.
			return nil, fmt.Errorf("failed to fetch from URL source %s", lib.SkillSourceOrigin(*file.SourceURL))
		}
		return data, nil

	case tables.SkillSourceTypeText, tables.SkillSourceTypeDataURL, tables.SkillSourceTypeUpload:
		// Handle transient pre-storage content (available at create/update time
		// before files are persisted to blob/object storage).
		if file.InlineContent != nil && *file.InlineContent != "" {
			return []byte(*file.InlineContent), nil
		}
		if file.DataURL != nil && *file.DataURL != "" {
			parts := strings.SplitN(*file.DataURL, ",", 2)
			if len(parts) == 2 {
				if strings.Contains(parts[0], ";base64") {
					data, err := base64.StdEncoding.DecodeString(parts[1])
					if err == nil {
						return data, nil
					}
				} else {
					// Plain data URL payloads are percent-encoded; '+' remains literal here.
					data, err := url.PathUnescape(parts[1])
					if err != nil {
						return nil, fmt.Errorf("dataurl percent decode failed: %w", err)
					}
					return []byte(data), nil
				}
			}
		}
		return fetchStoredFileContent(ctx, file, objStore)

	default:
		return nil, fmt.Errorf("unsupported source type %s", file.SourceType)
	}
}

// ============================================================================
// Generic zip download
// ============================================================================

// allSkillsZipDownload serves GET /api/skills/serve/all/download.zip
// Returns a zip archive containing all skills.
func (h *SkillsServingHandler) allSkillsZipDownload(ctx *fasthttp.RequestCtx) {
	releaseSlot, ok := acquireSkillsCorpusServeSlot(ctx)
	if !ok {
		return
	}
	skills, err := h.listAllSkills(ctx, false)
	if err != nil {
		releaseSlot()
		logger.Error("all-skills zip: failed to list skills: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to list skills")
		return
	}

	ctx.SetContentType("application/zip")
	ctx.Response.Header.Set("Content-Disposition", `attachment; filename="all-skills.zip"`)
	ctx.SetStatusCode(fasthttp.StatusOK)

	streamCtx, cancelStream := context.WithCancel(context.Background())
	requestDone := ctx.Done()
	go func() {
		select {
		case <-requestDone:
			cancelStream()
		case <-streamCtx.Done():
		}
	}()

	// Stream the zip directly to the response -- no full in-memory buffer.
	// The corpus slot is held until the stream writer finishes.
	ctx.Response.SetBodyStreamWriter(func(w *bufio.Writer) {
		defer releaseSlot()
		defer cancelStream()
		zw := zip.NewWriter(w)

		for _, s := range skills {
			full, err := h.store.GetSkillByName(streamCtx, s.Name)
			if err != nil {
				logger.Error("all-skills zip: failed to get skill %s: %v", s.Name, err)
				continue
			}
			composed := composeSkillMD(full)
			if err := writeZipEntry(zw, path.Join(full.Name, "SKILL.md"), []byte(composed)); err != nil {
				logger.Error("all-skills zip: failed to write skill %s manifest: %v", full.Name, err)
				return
			}

			for i := range full.Files {
				file := &full.Files[i]
				data, err := fetchFileContentForArchive(streamCtx, file, h.objectStore)
				if err != nil {
					continue
				}
				filePath := buildSkillFilePath(full.Name, file)
				if err := writeZipEntry(zw, filePath, data); err != nil {
					logger.Error("all-skills zip: failed to write file %s/%s: %v", full.Name, file.Path, err)
					return
				}
			}
			// Flush after each skill so data trickles to the client
			// instead of buffering the entire archive.
			if err := w.Flush(); err != nil {
				logger.Error("all-skills zip: failed to flush response: %v", err)
				return
			}
		}

		if err := zw.Close(); err != nil {
			logger.Error("all-skills zip: failed to close zip: %v", err)
			return
		}
		if err := w.Flush(); err != nil {
			logger.Error("all-skills zip: failed to flush response: %v", err)
		}
	})
}

// genericZipDownload serves GET /api/skills/serve/{skill-name}/download.zip
// Returns a raw Agent Skills directory zip without the plugin wrapper.
func (h *SkillsServingHandler) genericZipDownload(ctx *fasthttp.RequestCtx) {
	skill, ok := h.lookupSkillByPathParam(ctx)
	if !ok {
		return
	}

	ctx.SetContentType("application/zip")
	ctx.Response.Header.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.zip"`, skill.Name))
	ctx.SetStatusCode(fasthttp.StatusOK)

	streamCtx, cancelStream := context.WithCancel(context.Background())
	requestDone := ctx.Done()
	go func() {
		select {
		case <-requestDone:
			cancelStream()
		case <-streamCtx.Done():
		}
	}()

	// Stream the zip directly to the response -- no full in-memory buffer.
	ctx.Response.SetBodyStreamWriter(func(w *bufio.Writer) {
		defer cancelStream()
		zw := zip.NewWriter(w)

		// Write SKILL.md
		composed := composeSkillMD(skill)
		if err := writeZipEntry(zw, path.Join(skill.Name, "SKILL.md"), []byte(composed)); err != nil {
			logger.Error("skill %s: zip: failed to write manifest: %v", skill.Name, err)
			return
		}

		// Write files
		for i := range skill.Files {
			file := &skill.Files[i]
			data, err := fetchFileContentForArchive(streamCtx, file, h.objectStore)
			if err != nil {
				logger.Error("skill %s: zip: failed to fetch file %s: %v", skill.Name, file.Path, err)
				continue
			}

			filePath := buildSkillFilePath(skill.Name, file)
			if err := writeZipEntry(zw, filePath, data); err != nil {
				logger.Error("skill %s: zip: failed to write file %s: %v", skill.Name, file.Path, err)
				return
			}
			// Flush after each file so data trickles to the client.
			if err := w.Flush(); err != nil {
				logger.Error("skill %s: zip: failed to flush response: %v", skill.Name, err)
				return
			}
		}

		if err := zw.Close(); err != nil {
			logger.Error("skill %s: failed to close zip: %v", skill.Name, err)
			return
		}
		if err := w.Flush(); err != nil {
			logger.Error("skill %s: zip: failed to flush response: %v", skill.Name, err)
		}
	})
}

// ============================================================================
// Helpers
// ============================================================================

func writeZipEntry(zw *zip.Writer, name string, data []byte) error {
	fw, err := zw.Create(name)
	if err != nil {
		return err
	}
	if _, err := fw.Write(data); err != nil {
		return err
	}
	return nil
}

// buildSkillFilePath computes the relative file path within the skill directory.
// e.g., <skill-name>/nested/path/file.py
func buildSkillFilePath(skillName string, file *tables.TableSkillFile) string {
	return path.Join(skillName, file.Path)
}

// skillsServingWorkContext returns the context to hand to the config store, the object store
// and outbound HTTP clients while serving a skills request. Background-rooted because these
// paths read no request values; see RequestWorkContext for why the RequestCtx is never used.
func skillsServingWorkContext() (context.Context, context.CancelFunc) {
	return RequestWorkContext(context.Background(), RequestWorkTimeout)
}

// lookupSkillByPathParam extracts the skill-name path parameter and fetches the skill.
func (h *SkillsServingHandler) lookupSkillByPathParam(ctx *fasthttp.RequestCtx) (*tables.TableSkill, bool) {
	name, ok := decodeStringPathParam(ctx, "skill-name", "skill name")
	if !ok {
		return nil, false
	}

	lookupCtx, cancel := skillsServingWorkContext()
	defer cancel()

	skill, err := h.store.GetSkillByName(lookupCtx, name)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("skill %q not found", name))
			return nil, false
		}
		logger.Error("failed to get skill %s: %v", name, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to retrieve skill")
		return nil, false
	}
	return skill, true
}

func decodeStringPathParam(ctx *fasthttp.RequestCtx, paramName, displayName string) (string, bool) {
	val := ctx.UserValue(paramName)
	if val == nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("%s is required", displayName))
		return "", false
	}
	raw, ok := val.(string)
	if !ok || raw == "" {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid %s", displayName))
		return "", false
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil || decoded == "" {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid %s", displayName))
		return "", false
	}
	return decoded, true
}

// listAllSkills fetches all skills for marketplace generation. With includeFiles, each skill's
// Files holds its served version's file rows, without blob data.
func (h *SkillsServingHandler) listAllSkills(ctx *fasthttp.RequestCtx, includeFiles bool) ([]tables.TableSkill, error) {
	listCtx, cancel := skillsServingWorkContext()
	defer cancel()
	// Use a large limit to get all skills for the marketplace catalog
	skills, _, err := h.store.ListSkills(listCtx, configstore.SkillListQueryParams{Limit: 10000, SortBy: "name", Order: "asc", IncludeFiles: includeFiles})
	if err != nil {
		logger.Error("failed to list skills for marketplace: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "failed to list skills")
		return nil, err
	}
	return skills, nil
}

// requireMarketplaceURL disables marketplace routes without affecting management or downloads.
func (h *SkillsServingHandler) requireMarketplaceURL(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		if h.config.GetSkillsExternalClientURL() == "" {
			SendError(ctx, fasthttp.StatusServiceUnavailable, "skills marketplace disabled: configure skills_external_client_url")
			return
		}
		next(ctx)
	}
}
