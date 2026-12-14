// Package sourcecontrol is the sourceControlAccess component of the aiarch
// server's ResourceAccess layer — the PROVIDER-OPAQUE port over the
// GitHub-App-lifecycle volatility (contract #1, ISourceControlLifecycle) and the
// PR-merge-rail face of GitTarget (contract #2, IPullRequestRail). It is the only
// component permitted to perform GitHub-App-lifecycle operations and the
// branch→PR→gate→merge rail (architecture.dsl: the sole sourceControlAccess ->
// github edge).
//
// THE LOAD-BEARING LAYER RULES (sourceControlAccess.md §1/§5,
// sourceControlAccess-pullrequestrail.md §1/§5; [[the-method-layers]]):
//
//   - PROVIDER OPACITY. The public surface carries ZERO GitHub wire/data lexemes
//     (installation_token, ghs_…, installation id, App JWT, owner/repo,
//     workflow_dispatch, /pulls, /merge, required_status_checks). The opaque
//     value types (AccountRef, RepoAdoptionSpec, ManagedFile,
//     RepoRef, RepoCredential, CommitRef,
//     BranchName/Ref, PullRequestSpec/Ref/Status, MergeResult, ReviewSubmission)
//     wrap the vendor ids; callers never parse them. ALL GitHub vocabulary lives
//     inside the framework-go-infrastructure-github satellite and this package's
//     github.go translation/error-mapping — never on the port.
//
//   - NO RA→RA CALL. getInstallationToken RETURNS a short-lived RepoCredential;
//     it is never stored across seams nor handed to another RA. The calling
//     Manager threads it into the IPullRequestRail verbs (and the GitTarget
//     seams) as a caller-supplied `cred` parameter, exactly as it threads
//     idempotencyKey. This component imports and calls no other ResourceAccess.
//
//   - NO TEMPORAL. Every method is plain Go; the calling Manager wraps each call
//     in a Temporal Activity it owns and chooses retry/timeout there. Errors carry
//     an accurate fwra.Retryable flag (seeded from kind); the component never
//     reads Temporal context.
//
//   - IDEMPOTENCY via deterministic names / desired-state: re-installing,
//     re-provisioning, re-opening a branch/PR, re-merging, and re-applying branch
//     protection are no-op successes. The optional caller-supplied
//     fwra.IdempotencyKey is carried for traceability only.
//
// The concrete GitHub-App-backed implementation (the UNEXPORTED access impl, built by
// the generated NewGitHubSourceControlAccess constructor) lives in github.go; the
// vendor REST/JWT wire code lives in the framework-go-infrastructure-github
// satellite behind the githubClient seam — the ONLY place this RA speaks GitHub.
package sourcecontrol

// github.go is the concrete GitHub-App-backed implementation of both
// sourceControlAccess contracts. It is the ONLY place this RA speaks GitHub: it
// delegates every wire call to the framework-go-infrastructure-github satellite
// (behind the githubClient seam) and translates between the provider-neutral
// contract value types and the satellite's GitHub-flavoured signatures. No GitHub
// lexeme crosses back across the port; no Temporal is imported; no other RA is
// called.
//
// REPO ADDRESSING (provider-opaque): a RepoRef wraps "account|fullName"
// internally (account = the org login, fullName = owner/repo). Callers treat the
// whole thing as opaque. The package splits it back apart here to drive the
// satellite — the only place owner/repo is a known shape.
//
// TOKEN CACHING (contract #1 §2.3 / D-SC Q4 ruling — PERMITTED, in-seam only):
// GetInstallationToken serves a still-valid cached installation token within THIS
// seam's own process to avoid GitHub's token-mint rate limit. The cache is NEVER
// shared across seams (that would be a covert RA→RA channel); it is a pure
// memoization of "the credential I would mint anyway". A token is treated as
// valid only with a safety margin before its real ExpiresAt.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"

	fwgithub "github.com/mixofreality-studio/archistrator-platform/framework-go-infrastructure-github"
	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"
	methodassets "github.com/mixofreality-studio/archistrator-platform/method-assets"
)

// workflowPathPrefix is the bounded path-prefix the workflow file must live under.
// Files under it are aiarch-managed (the agentic design workflow).
const workflowPathPrefix = ".github/workflows/"

// claudePathPrefix is the bounded path-prefix of the methodassets prompt surface —
// the .claude/ agents/commands/skills tree (plus the module's seat manifest) the
// managed scaffold seats and the managed-scaffold sync converges (spec §5 amendment,
// 2026-07-13). Files under it are aiarch-managed method-assets content.
const claudePathPrefix = ".claude/"

// scaffoldRootPaths is the exact set of non-workflow files CommitManagedFiles is permitted
// to seat. Together with workflowPathPrefix and claudePathPrefix these form the managed-file
// ALLOWLIST: the verb seats ONLY aiarch-managed files, never arbitrary content (§2.6,
// Non-goal #2). A path that is none of these is a ContractMisuse.
//
// go.mod, go.sum, Makefile, the dependency pins and appgen.json are birth-only: the app evolves
// them. The gate, the scenario
// make include, the lint baseline and .gitattributes are server-owned policy with no
// app-local edits, so they seat at birth AND ride the sync (managedSyncFiles).
var scaffoldRootPaths = map[string]bool{
	"go.mod":                  true,
	"go.sum":                  true,
	"Makefile":                true,
	methodassets.ArchGatePath: true,
	".golangci.yml":           true,
	".gitattributes":          true,
	".gitignore":              true,
	scenarioMakefilePath:      true,
	methodassets.DepsPinPath:  true,
	"appgen.json":             true,
}

// syncedScaffoldRoots is the part of scaffoldRootPaths the managed sync converges.
var syncedScaffoldRoots = map[string]bool{
	methodassets.ArchGatePath: true,
	".golangci.yml":           true,
	".gitattributes":          true,
	".gitignore":              true,
	scenarioMakefilePath:      true,
}

// scenarioMakefilePath is the scaffold's scenario-test make include, rendered
// module-root-relative by method-assets (the seated app module lives at the repo
// root, beside go.mod).
const scenarioMakefilePath = "Makefile.scenarios.mk"

// isManagedFilePath reports whether p is on the managed-file allowlist: under
// .github/workflows/, a clean path under .claude/ (the methodassets prompt surface),
// OR one of the known scaffold roots. This is the single gatekeeper that keeps
// CommitManagedFiles from becoming a "commit any file" smell.
func isManagedFilePath(p string) bool {
	if strings.HasPrefix(p, workflowPathPrefix) {
		return true
	}
	if isManagedClaudePath(p) {
		return true
	}
	return scaffoldRootPaths[p]
}

// isReadableFilePath is the READ allowlist: everything managed, plus a module's own appgen.json
// and go.mod. It is wider than the write allowlist on purpose and only on the read verbs: the
// delivery rail reads the module's config and module path to hold a design draft to the module it
// is built in, and a project whose Go module is not at the repo root (archistrator's own is under
// server/) keeps them one directory down. Writes stay on isManagedFilePath, so CommitManagedFiles
// can never seat a file there.
func isReadableFilePath(p string) bool {
	return isManagedFilePath(p) || isModuleFilePath(p)
}

// isModuleFilePath reports whether p is an appgen.json or go.mod in a module directory below the
// repo root: the same two files the root's scaffold roots name, one or more clean directories
// deeper. The path must equal its own path.Clean, carry no ".." segment, and not ride into the
// .git directory or a dependency tree, so no traversal and no vendored module's go.mod reaches
// the allowlist through the suffix.
func isModuleFilePath(p string) bool {
	if base := path.Base(p); (base != "appgen.json" && base != "go.mod") || p != path.Clean(p) || path.IsAbs(p) {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." || seg == ".git" || seg == "node_modules" || seg == "vendor" {
			return false
		}
	}
	return true
}

// isManagedClaudePath reports whether p is a CLEAN path under the managed .claude/
// tree. Path traversal can never ride the prefix onto the allowlist: the path must
// equal its own path.Clean (so ".claude/../x" — which cleans to "x" — and any
// embedded "a/.." segment are rejected structurally), must not be absolute, and must
// carry no ".." segment (belt-and-braces; Clean already removes them).
func isManagedClaudePath(p string) bool {
	if !strings.HasPrefix(p, claudePathPrefix) {
		return false
	}
	if p != path.Clean(p) || path.IsAbs(p) {
		return false
	}
	return !slices.Contains(strings.Split(p, "/"), "..")
}

// tokenSafetyMargin keeps a cached token from being served when it is within this
// window of expiry — so a consuming seam never gets a credential that expires
// mid-call. The Manager also re-mints before ExpiresAt; this is the in-seam guard.
const tokenSafetyMargin = 60 * time.Second

// repoRefSep separates the account login from the provider full name inside the
// opaque RepoRef. It is an internal encoding detail; callers never see it.
const repoRefSep = "|"

// projectRepoTopic is the GitHub topic every archistrator-ADOPTED project repo
// carries (applied at adopt time, 2026-06-15). It is the SOLE catalog-membership
// signal the discover-by-enumeration ListProjects path filters on (replacing the
// deleted cross-project registry index): a repo with this topic IS an aiarch
// project, and the project id IS the (user-supplied) repo name (name-as-identity).
//
// SENIOR-REVIEW AMENDMENT A1 (§10.1): because adopted repos are USER-NAMED (no
// "aiarch-" prefix), the old "aiarch-" name-prefix defensive fallback in isProjectRepo
// and the TrimPrefix in ProjectRepoRef.ProjectID() are DROPPED — the topic is the
// only membership signal, and the project id is the whole repo name.
const projectRepoTopic = "aiarch-project"

// githubClient is the package-internal seam over the satellite's GitHub-App
// client. It exists so the RA can be unit-tested against a fake without a live
// GitHub, and so the satellite stays the single home of GitHub wire vocabulary.
// The real implementation is *fwgithub.AppClient (adapted in adaptGitHubClient);
// tests substitute a fake.
type githubClient interface {
	FindInstallation(ctx context.Context, account string) (int64, error)
	MintInstallationToken(ctx context.Context, installationID int64) (token string, expiresAt time.Time, err error)
	CreateOrgRepo(ctx context.Context, account, name, instToken string, private bool, opts fwgithub.CreateRepoOptions) (fullName string, alreadyExists bool, err error)
	ListInstallationRepos(ctx context.Context, instToken string) ([]fwgithub.RepoInfo, error)
	SetRepoTopics(ctx context.Context, fullName, instToken string, topics []string) error

	// Adopt back-end: GetRepoMetadata is used ONLY for the reachability check
	// (404 → NotUnderInstallation); the aiarch-project topic is applied (best-effort)
	// via SetRepoTopics. (No description-set primitive exists on this seam — spec.Title
	// is not written to the repo; see AdoptProjectRepo.)
	// (The strict-empty branch-list + .aiarch path-probe primitives were removed by the
	// 2026-06-16 permissive-resume adopt ruling — adopt no longer probes content. The
	// satellite still implements ListRepoBranches/ProbeRepoPathExists; this seam just no
	// longer needs them.)
	GetRepoMetadata(ctx context.Context, fullName, instToken string) (fwgithub.RepoMetadata, error)

	// Agentic-standing back-end (2026-06-15 SC-B; generalized 2026-06-16; trees-API
	// transport 2026-07-17): seat/sync the managed-file scaffold. The converge COMPARES
	// via ONE recursive tree read (GetRepoTree — the entries carry git blob ids the RA
	// diffs against locally computed fwgithub.GitBlobSHA values, no per-file Contents
	// GET) and WRITES via ONE atomic multi-file commit (CommitFilesAtomic: blobs → tree
	// → commit → unforced ref fast-forward), replacing the old one-Contents-PUT-per-file
	// loop (~100 requests + one commit per drifted file — the App-quota burn). (The
	// seat-secret primitive was removed in the 2026-06-15 correction — aiarch does no
	// secret management; CLAUDE_CODE_OAUTH_TOKEN is user-provisioned via the Claude
	// Code GitHub App.)
	GetRepoTree(ctx context.Context, fullName, ref string, recursive bool, instToken string) (fwgithub.RepoTree, error)
	CommitFilesAtomic(ctx context.Context, fullName, branch, message string, files map[string][]byte, committer fwgithub.CommitSignature, instToken string) (commitSHA string, err error)

	// GetRepoContentsFile reads one file's bytes off the default branch (satellite
	// v0.1.4). It backs the managed-scaffold sync FAST-PATH: read the seated
	// .claude/.method-assets-manifest.json and compare its version against the
	// server's methodassets pin instead of converging every .claude/** file on
	// every design dispatch. A missing file is found=false, NOT an error.
	GetRepoContentsFile(ctx context.Context, fullName, path, instToken string) (content []byte, found bool, err error)

	CreateBranch(ctx context.Context, fullName, base, branch, instToken string) (alreadyExists bool, err error)
	OpenPullRequest(ctx context.Context, fullName, head, base, title, body, instToken string) (number int, alreadyExists bool, err error)
	GetPullStatus(ctx context.Context, fullName string, number int, instToken string) (fwgithub.PullStatus, error)
	PostReview(ctx context.Context, fullName string, number int, event, body, instToken string) error
	MergePullRequest(ctx context.Context, fullName string, number int, instToken string) (commit string, alreadyMerged bool, err error)
}

// *fwgithub.AppClient satisfies githubClient directly (method names + signatures
// match), so the satellite client IS the seam implementation — no adapter needed.
var _ githubClient = (*fwgithub.AppClient)(nil)

// access is the concrete GitHub-App-backed sourceControlAccess. It implements the
// single merged SourceControlAccess port (all eleven ops) over a single githubClient.
// It is UNEXPORTED (option-1 generated-DI): the package's only public surface is the
// generated SourceControlAccess interface + models + the generated
// NewGitHubSourceControlAccess constructor (plus the small hand-written catalog/locator
// surface — CatalogAccess + ProjectRepoRef — the projectstate catalog
// consumes, and the established free-function/named-scalar/error-alias exceptions).
type access struct {
	client githubClient
	// account is the org login under which repos are provisioned and installations
	// discovered. Provider-opaque to callers (it rides inside AccountRef/RepoRef);
	// the composition root supplies it.
	defaultAccount string
	// appSlug is the App's slug: the Bot actor the seated design workflow allows
	// (AppSlug) and the managed scaffold renders. A C-SC wiring detail off the
	// contract surface.
	appSlug string
	// repoPrivate selects repo visibility on provision (a provider hint, not a
	// contract field).
	repoPrivate bool
	// webHost is the forge's WEB host (scheme + host, no trailing slash) a repo's browsable
	// url is composed against: https://github.com by default, or the GHES root. Set by
	// NewGitHubSourceControl from the configured API base; the generated constructor leaves
	// the github.com default.
	webHost string
	// now is the clock (overridable in tests for deterministic cache expiry).
	now func() time.Time

	mu         sync.Mutex
	tokenCache map[string]cachedToken // key: RepoRef.String()
	// scaffoldSynced memoizes, per repo, the methodassets version whose FULL
	// sync-scoped file set this process has successfully converged (F-QA2-36
	// torn-state guard — see managedSyncMemo). key: RepoRef.String().
	scaffoldSynced map[string]string
}

type cachedToken struct {
	token     string
	expiresAt time.Time
}

// compile-time proof access satisfies the merged port + the catalog/locator surface.
var (
	_ SourceControlAccess = (*access)(nil)
	_ CatalogAccess       = (*access)(nil)
)

// newGitHubSourceControlAccess is the hand-written, unexported builder behind the
// generated NewGitHubSourceControlAccess constructor (option-1 delegated DI). client is
// the framework GitHub-App satellite client (*fwgithub.AppClient, which satisfies the
// unexported githubClient seam directly; tests point a real AppClient at a fake GitHub
// HTTP boundary); defaultAccount is the org login; appSlug is the App slug for branch
// protection. It performs no IO and returns the SourceControlAccess interface so the
// concrete impl stays unexported.
func newGitHubSourceControlAccess(client *fwgithub.AppClient, defaultAccount, appSlug string, repoPrivate bool) (SourceControlAccess, error) {
	if client == nil {
		return nil, fwra.New(fwra.ContractMisuse, "NewGitHubSourceControlAccess: nil github client")
	}
	if strings.TrimSpace(defaultAccount) == "" {
		return nil, fwra.New(fwra.ContractMisuse, "NewGitHubSourceControlAccess: empty account")
	}
	return &access{
		client:         client,
		defaultAccount: strings.TrimSpace(defaultAccount),
		appSlug:        strings.TrimSpace(appSlug),
		repoPrivate:    repoPrivate,
		webHost:        githubWebHost(""),
		now:            time.Now,
		tokenCache:     map[string]cachedToken{},
		scaffoldSynced: map[string]string{},
	}, nil
}

// ---------------------------------------------------------------------------
// RepoRef encoding helpers (the only place owner/repo shape is known here).
// ---------------------------------------------------------------------------

func makeRepoRef(account, fullName string) RepoRef {
	return RepoRef(account + repoRefSep + fullName)
}

// splitRepoRef recovers (account, fullName) from an opaque RepoRef. A malformed
// ref (no separator / empty parts) is a ContractMisuse the caller's verb surfaces.
func splitRepoRef(r RepoRef) (account, fullName string, err error) {
	parts := strings.SplitN(string(r), repoRefSep, 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fwra.New(fwra.ContractMisuse, "sourcecontrol: malformed RepoRef")
	}
	return parts[0], parts[1], nil
}

// deterministicRepoName maps a ProjectID to its repo name. Under name-as-identity
// (2026-06-15, A1 §10.1) the project name == the repo name, so this is the IDENTITY
// map (the old "aiarch-"+id prefix is dropped). It is kept as a named function so
// the projectID→repoName re-derivation (RepoRefForProject / the composition root's
// cloudCredentialMinter) stays a single pure mapping the RA owns; the degeneration
// to identity keeps that re-derivation shape-unchanged (no head-state repo-ref
// column is forced — §10.1 Q7 determination).
func deterministicRepoName(p ProjectID) string {
	return string(p)
}

// AppSlug reports the configured GitHub App slug — the Bot actor the seated DESIGN
// workflow allow-lists via allowed_bots (the design workflow is always
// workflow_dispatch'ed by this App, a Bot actor, which claude-code-action refuses
// unless allow-listed). It is OFF the frozen SourceControlAccess contract: a wiring
// detail on the hand-written auxiliary surface, reached by the birth-scaffold seam via
// the package-level RailAppSlug helper. Empty when the App slug is unconfigured (a
// repo-less dev server) — RailAppSlug then yields "" and allowed_bots is omitted.
func (a *access) AppSlug() string {
	return a.appSlug
}

// ---------------------------------------------------------------------------
// Contract #1 — ISourceControlLifecycle.
// ---------------------------------------------------------------------------

// AdoptProjectRepo verifies the user's EXISTING repo (spec.RepoName under
// spec.Account) is reachable under the App installation, then BEST-EFFORT tags it
// with the aiarch-project topic and returns its RepoRef. It REPLACES
// ProvisionProjectRepo (2026-06-15 agentic pivot): aiarch no longer CREATES the
// repo — the user supplies the repo. (NB: spec.Title is NOT applied as a repo
// description here — this seam has no description-set primitive; the topic is the
// SOLE mutation. The catalog renders the title from the committed project state,
// not from the repo description. The old doc claim "+ spec.Title as description"
// was aspirational and never wired.)
//
// PERMISSIVE-RESUME ADOPT (founder ruling 2026-06-16, REPLACES the strict-empty
// policy). adopt succeeds REGARDLESS of repo content: a README, a claude.yml (from
// the Claude Code GitHub App install), an existing .aiarch/ tree from a prior run —
// all fine. The emptiness probe and the RepoNotEmpty/Conflict hard-fail are GONE.
// "If the repo already has .aiarch/, just re-initialize the project with that repo
// from its current progress" — the RESUME is handled one layer up (the projectState
// CreateProject reads the committed state and returns it).
//
// BEST-EFFORT TOPIC TAGGING (founder ruling 2026-07-04, SUPERSEDES part of the
// 2026-06-16 adopt policy). Onboarding now requires the USER to create the repo and
// install the aiarch App on it FIRST, and the App must NOT be required to hold the
// `administration` permission "for the time being". A GitHub App needs
// administration:write to set repo topics (PUT /repos/{repo}/topics), so on an
// installation carrying only contents:write + metadata:read the topic PUT 403s. That
// 403 must NOT sink the whole adoption (the live failure that motivated this: a valid
// installation, reachable repo, but SetRepoTopics 403 → CreateProject 503'd). So:
//
//   - reachability (GetRepoMetadata) stays a HARD error — the App MUST be installed:
//   - not under the installation        → NotFound  (surfaced "NotUnderInstallation")
//   - topic tagging is BEST-EFFORT:
//   - SetRepoTopics fails with Auth (401/403, missing permission) → WARN + PROCEED
//   - SetRepoTopics fails Transient/Infrastructure/other (real outage) → HARD error
//     (a genuine outage must not be masked as a silent skip)
//   - under the installation (ANY content) → SUCCESS (topic applied, or skipped-with-WARN)
//   - empty RepoName / Account          → ContractMisuse (before any wire call)
//
// EARMARK (temporary): best-effort tagging is a stopgap until the App permission story
// is settled. The consequence is real — cloudProjectCatalog discovers projects BY the
// aiarch-project topic, so a repo whose topic never applied is invisible to catalog
// enumeration. Until the App can be granted administration (or topics move to a
// contents-permission mechanism), onboarding tells the user to add the topic manually
// (see webApp CreateProjectDialog "BEFORE YOU ADOPT").
//
// Idempotent on the repo name: re-adopting an already-tagged repo re-applies the topic
// (converged → effective no-op); a permission-blocked re-adopt is a WARN no-op.
func (a *access) AdoptProjectRepo(rc fwra.Context, spec RepoAdoptionSpec) (RepoRef, error) {
	ctx := rc.Context
	if strings.TrimSpace(spec.RepoName) == "" {
		return "", fwra.New(fwra.ContractMisuse, "AdoptProjectRepo: empty RepoName")
	}
	acct := a.resolveAccount(spec.Account)
	if acct == "" {
		return "", fwra.New(fwra.ContractMisuse, "AdoptProjectRepo: empty account")
	}
	instToken, err := a.installationTokenForAccount(ctx, acct)
	if err != nil {
		return "", err
	}
	fullName := acct + "/" + spec.RepoName

	// 1. Reachability under the installation — the one real error. GetRepoMetadata 404s
	//    (→ NotFound) when the repo is not reachable by the installation token;
	//    re-surface as the actionable NotUnderInstallation onboarding block.
	if _, err := a.client.GetRepoMetadata(ctx, fullName, instToken); err != nil {
		if kindOfErr(err) == fwra.NotFound {
			return "", fwra.New(fwra.NotFound,
				"AdoptProjectRepo: NotUnderInstallation — repo "+fullName+" is not reachable under the aiarch App installation (install the App on this repo, or move it under the installed org)")
		}
		return "", err
	}

	// 2. Adopt regardless of content: BEST-EFFORT apply the aiarch-project topic. This
	//    is the only mutation. Idempotent: re-applying a converged topic is an effective
	//    no-op. The repo's pre-existing content (README/claude.yml/.aiarch from a prior
	//    run) is NOT probed and NOT a blocker — RESUME (loading any committed project
	//    state) is handled by projectStateAccess.CreateProject, not here.
	//
	//    Founder ruling 2026-07-04: the App is NOT required to hold `administration`
	//    for the time being, but setting topics needs administration:write, so this PUT
	//    can 403 (→ fwra.Auth) on a contents+metadata-only installation. Degrade ONLY on
	//    Auth (a permission/credential terminal): WARN and proceed with adoption. Every
	//    other failure — Transient/RateLimited/Infrastructure/Unknown — is a real outage
	//    and stays a HARD error so a genuine failure is never masked as a silent skip.
	if err := a.client.SetRepoTopics(ctx, fullName, instToken, []string{projectRepoTopic}); err != nil {
		if kindOfErr(err) != fwra.Auth {
			return "", err
		}
		slog.WarnContext(ctx,
			"AdoptProjectRepo: topic tagging skipped — App lacks permission to set repo topics (needs administration:write); proceeding with adoption. The user must add the topic manually for cloud catalog discovery",
			"repo", fullName, "topic", projectRepoTopic, "cause", err.Error())
	}
	return makeRepoRef(acct, fullName), nil
}

// CatalogAccess is the small hand-written catalog/locator/token surface the
// projectStateAccess catalog + git-credential minter consume at the COMPOSITION ROOT
// (cmd/server). These ops are deliberately NOT on the merged SourceControlAccess contract:
// ListProjectRepos returns the provider-neutral ProjectRepoRef catalog rows; RepoRefForProject
// is a pure re-derivation of the deterministic per-project repo ref (no IO); the
// GetInstallationToken*For* verbs mint installation-scoped credentials the catalog enumeration
// + per-project git reads run under. They keep their plain context.Context signatures (the
// catalog/minter call them with ctx, not the RA call Context). The unexported access impl
// satisfies this alongside SourceControlAccess — it is the AUXILIARY hand-written public
// surface the option-1 sweep keeps off the frozen 10-op contract (reported, not forced onto
// the generated interface).
type CatalogAccess interface {
	ListProjectRepos(ctx context.Context, account AccountRef) ([]ProjectRepoRef, error)
	RepoRefForProject(account AccountRef, projectID ProjectID) (RepoRef, error)
	GetInstallationTokenForProject(ctx context.Context, account AccountRef, projectID ProjectID) (RepoCredential, error)
	GetInstallationTokenForAccount(ctx context.Context, account AccountRef) (RepoCredential, error)
}

// ProjectRepoRef is the discovery row ListProjectRepos returns: the per-project repo
// the catalog read maps to a ProjectSummary. Under name-as-identity (2026-06-15, A1)
// the repo Name IS the project id. It carries the (user-supplied) repo name, the
// repo's full name, and the repo description (the project title set at adopt) +
// topics — provider-NEUTRAL value fields the projectstate RA consumes WITHOUT
// touching GitHub itself.
type ProjectRepoRef struct {
	// Name is the user-supplied repo name == the project id (name-as-identity).
	Name string
	// FullName is owner/name (used to address the repo for the per-project state read).
	FullName string
	// Description is the human title set at adopt (the project name) — lets the
	// catalog render a title without a per-repo project.json read.
	Description string
	// Topics are the repo's topics (carries projectRepoTopic for an aiarch project).
	Topics []string
}

// ProjectID returns the logical project id — the WHOLE repo name (name-as-identity,
// A1 §10.1: the "aiarch-" TrimPrefix is dropped; adopted repos are user-named).
func (r ProjectRepoRef) ProjectID() string {
	return r.Name
}

// ListProjectRepos enumerates the archistrator-managed project repos under `account`
// by listing the GitHub App installation's repositories and filtering to the
// aiarch-project topic (the SOLE membership signal — A1 §10.1 dropped the "aiarch-"
// name-prefix fallback, since adopted repos are user-named). This is the
// discover-by-enumeration catalog seam that REPLACES the
// deleted cross-project registry index: the set of project repos IS the catalog. The
// cred is unused in the cloud path (the installation token is minted in-seam, like
// ProvisionProjectRepo), but is accepted to mirror the provider-neutral cred-threaded
// shape the projectstate RA's other verbs use; a zero cred is permitted here because
// the in-seam mint owns the credential for enumeration.
func (a *access) ListProjectRepos(ctx context.Context, account AccountRef) ([]ProjectRepoRef, error) {
	acct := a.resolveAccount(account)
	if acct == "" {
		return nil, fwra.New(fwra.ContractMisuse, "ListProjectRepos: empty account")
	}
	instToken, err := a.installationTokenForAccount(ctx, acct)
	if err != nil {
		return nil, err
	}
	repos, err := a.client.ListInstallationRepos(ctx, instToken)
	if err != nil {
		return nil, err
	}
	out := make([]ProjectRepoRef, 0, len(repos))
	for _, r := range repos {
		if !isProjectRepo(r) {
			continue
		}
		out = append(out, ProjectRepoRef{
			Name:        r.Name,
			FullName:    r.FullName,
			Description: r.Description,
			Topics:      r.Topics,
		})
	}
	return out, nil
}

// isProjectRepo decides whether a listed repo is an archistrator project repo: it
// carries the aiarch-project topic. A1 §10.1: the topic is the SOLE membership
// signal (the "aiarch-" name-prefix fallback is dropped — adopted repos are
// user-named, so a name prefix is meaningless).
func isProjectRepo(r fwgithub.RepoInfo) bool {
	return slices.Contains(r.Topics, projectRepoTopic)
}

// kindOfErr extracts the fwra.Kind from an error (Unknown if not an fwra.Error).
func kindOfErr(err error) fwra.Kind {
	var fe *fwra.Error
	if errors.As(err, &fe) {
		return fe.Kind
	}
	return fwra.Unknown
}

// GetInstallationToken mints (or serves a still-valid in-seam-cached) short-lived
// RepoCredential scoped to `repo`. Returned, never recorded sideways.
func (a *access) GetInstallationToken(rc fwra.Context, repo RepoRef) (RepoCredential, error) {
	ctx := rc.Context
	if RepoRefIsZero(repo) {
		return RepoCredential{}, fwra.New(fwra.ContractMisuse, "GetInstallationToken: zero RepoRef")
	}
	acct, _, err := splitRepoRef(repo)
	if err != nil {
		return RepoCredential{}, err
	}

	// In-seam cache (D-SC Q4): serve a still-valid token (with a safety margin).
	if tok, ok := a.cachedToken(RepoRefString(repo)); ok {
		return RepoCredential{Bytes: []byte(tok.token), ExpiresAt: tok.expiresAt}, nil
	}

	id, err := a.client.FindInstallation(ctx, acct)
	if err != nil {
		return RepoCredential{}, err
	}
	token, expiresAt, err := a.client.MintInstallationToken(ctx, id)
	if err != nil {
		return RepoCredential{}, err
	}
	a.storeToken(RepoRefString(repo), cachedToken{token: token, expiresAt: expiresAt})
	return RepoCredential{Bytes: []byte(token), ExpiresAt: expiresAt}, nil
}

// CommitManagedFiles seats the aiarch-MANAGED project scaffold — the
// claude-code-action design workflow PLUS the go-test gate (the tidied module, the
// Makefile and internal/aiarch_arch_test.go) — at project birth.
// Every file's path is enforced against
// the managed-file ALLOWLIST (under .github/workflows/, OR a known scaffold root) so
// this verb can never become a general "commit any file" smell (§2.6, Non-goal #2);
// a path off the allowlist is a ContractMisuse.
//
// TREES-API TRANSPORT (2026-07-17; replaces the sequential per-file Contents-PUT
// loop): the bundle is compared via ONE recursive tree read (blob-SHA diff computed
// locally) and every drifted file lands in ONE atomic git-data commit — see
// putManagedFiles. A bundle already byte-identical on the branch writes nothing.
// The returned CommitRef is the single resulting commit (or the converged tip's
// opaque tree token on a no-op).
func (a *access) CommitManagedFiles(rc fwra.Context, repo RepoRef, files []ManagedFile, cred RepoCredential) (CommitRef, error) {
	ref, _, err := a.putManagedFiles(rc.Context, repo, files, ManagedCommitMessage, cred)
	return ref, err
}

// SyncManagedFiles is the hand-written auxiliary MANAGED-SCAFFOLD SYNC surface
// (2026-07-06), OFF the frozen contract like AppSlug / GetInstallationTokenForProject:
// the same allowlist-guarded, tree-diff + atomic-commit converge as CommitManagedFiles, but
// with a CALLER-SUPPLIED commit message (a sync commit names the file + the pin it
// refreshed to, not the birth-seat message) and an explicit changed report (true ⇔ at
// least one file drifted and a commit was written; false ⇔ byte-identical, no commit).
// Reached via the sourcecontrol.SyncManagedScaffold package helper (managedFileSyncer).
func (a *access) SyncManagedFiles(ctx context.Context, repo RepoRef, files []ManagedFile, message string, cred RepoCredential) (CommitRef, bool, error) {
	if strings.TrimSpace(message) == "" {
		return "", false, fwra.New(fwra.ContractMisuse, "SyncManagedFiles: empty commit message")
	}
	return a.putManagedFiles(ctx, repo, files, message, cred)
}

// ReadManagedFile reads one aiarch-managed file's bytes off the repo's default branch
// (spec §12 B6, A7-5: the managed-file read is a contract op). A missing file is
// Found=false, not an error. The read allowlist (the write allowlist plus a module's appgen.json and go.mod) guards
// it, so this can never become a "read any file" smell. The SyncManagedScaffold
// helper reads the seated .claude/.method-assets-manifest.json through it to
// fingerprint the seated .claude tree by version instead of converging ~100 files on
// every design dispatch.
func (a *access) ReadManagedFile(rc fwra.Context, repo RepoRef, p string, cred RepoCredential) (ManagedFileRead, error) {
	_, fullName, err := a.requireRepoCred(repo, cred)
	if err != nil {
		return ManagedFileRead{}, err
	}
	if !isReadableFilePath(p) {
		return ManagedFileRead{}, fwra.New(fwra.ContractMisuse,
			"ReadManagedFile: path "+p+" is not an aiarch-managed file")
	}
	content, found, err := a.client.GetRepoContentsFile(rc.Context, fullName, p, credStr(cred))
	if err != nil {
		return ManagedFileRead{}, err
	}
	return ManagedFileRead{Content: content, Found: found}, nil
}

// ManagedScaffoldSynced / RecordManagedScaffoldSynced implement the managedSyncMemo
// auxiliary surface (F-QA2-36): the per-process record of which repos this access has
// proven current by a FULL sync-set converge, keyed by repo and methodassets version
// (a server upgrade naturally invalidates every entry). Same off-contract discovery
// pattern as SyncManagedFiles / AppSlug.
func (a *access) ManagedScaffoldSynced(repo RepoRef, version string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.scaffoldSynced[RepoRefString(repo)] == version
}

func (a *access) RecordManagedScaffoldSynced(repo RepoRef, version string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.scaffoldSynced[RepoRefString(repo)] = version
}

// managedScaffoldBranch is the branch the managed-scaffold seat/sync converges —
// "main", the rail-wide default-branch assumption this RA already bakes into
// OpenBranch (cuts from main).
const managedScaffoldBranch = "main"

// putManagedFiles is the SHARED seat/sync write behind CommitManagedFiles (the frozen
// birth-seat verb, fixed ManagedCommitMessage) and SyncManagedFiles (the auxiliary
// sync, caller message + drift report). One implementation, one allowlist gatekeeper.
//
// TREES-API TRANSPORT (2026-07-17; replaces the fetch-compare-put Contents loop that
// cost ~1 GET + up to 1 PUT/commit PER FILE — the App-quota burn):
//
//   - COMPARE: ONE recursive GetRepoTree of the branch head. The tree entries carry
//     git blob ids, and the expected id of each desired file is computed LOCALLY
//     (fwgithub.GitBlobSHA over the embedded bytes), so the whole diff is in-memory —
//     zero per-file reads. A NotFound tree (unborn branch / fresh repo) means
//     everything drifts. A truncated listing (repos beyond the recursive-tree cap)
//     is not a sound diff base, so every file is treated as drifted — the write is
//     converging and idempotent, so over-writing is always correct, just less lazy.
//   - WRITE: ONE CommitFilesAtomic carrying ALL drifted files — INCLUDING the seat
//     manifest — as a single commit (blobs → tree-on-base → commit → unforced ref
//     fast-forward). TRUE ATOMICITY replaces the old manifest-last ordering
//     (F-QA2-36): nothing is reachable until the final ref update, so an interrupted
//     write leaves the old manifest AND tree fully intact and the next sync retries
//     the whole converge; a torn manifest-over-half-old-tree state is structurally
//     impossible.
//
// A concurrent-writer ref race surfaces as Conflict; per §3 this is the ONE
// retryable Conflict on this seam (retry-by-re-read).
func (a *access) putManagedFiles(ctx context.Context, repo RepoRef, files []ManagedFile, message string, cred RepoCredential) (CommitRef, bool, error) {
	_, fullName, err := a.requireRepoCred(repo, cred)
	if err != nil {
		return "", false, err
	}
	if len(files) == 0 {
		return "", false, fwra.New(fwra.ContractMisuse, "CommitManagedFiles: empty fileset")
	}

	if err := validateManagedFileSet(files); err != nil {
		return "", false, err
	}

	// COMPARE — one tree read; blob-SHA diff computed locally.
	seated := map[string]string{}
	treeSHA := ""
	unsound := false // absent or truncated tree → every file drifts
	tree, terr := a.client.GetRepoTree(ctx, fullName, managedScaffoldBranch, true, credStr(cred))
	switch {
	case terr == nil:
		treeSHA = tree.SHA
		unsound = tree.Truncated
		for _, e := range tree.Entries {
			if e.Type == "blob" {
				seated[e.Path] = e.SHA
			}
		}
	case kindOfErr(terr) == fwra.NotFound:
		unsound = true // unborn branch / fresh repo: nothing seated yet
	default:
		return "", false, terr
	}

	drifted := map[string][]byte{}
	for _, f := range files {
		if unsound || seated[f.Path] != fwgithub.GitBlobSHA(f.Content) {
			drifted[f.Path] = f.Content
		}
	}
	if len(drifted) == 0 {
		// Fully converged — NO write, no commit. The returned CommitRef is the
		// converged tip's tree id: an OPAQUE existing-state token (callers never
		// parse a CommitRef), kept non-zero so idempotent re-seats still return a
		// handle without paying an extra head-resolving request.
		return CommitRef(treeSHA), false, nil
	}

	// WRITE — one atomic commit carrying every drifted file (manifest included).
	commitSHA, cerr := a.client.CommitFilesAtomic(ctx, fullName, managedScaffoldBranch, message, drifted, fwgithub.CommitSignature{}, credStr(cred))
	if cerr != nil {
		if fe := asFwraError(cerr); fe != nil && fe.Kind == fwra.Conflict {
			fe.Retryable = true
			return "", false, fe
		}
		return "", false, cerr
	}
	return CommitRef(commitSHA), true, nil
}

// validateManagedFileSet checks putManagedFiles' whole fileset BEFORE any wire
// call, so an off-allowlist or empty-content file rejects the bundle atomically
// at the pre-condition.
func validateManagedFileSet(files []ManagedFile) error {
	for _, f := range files {
		if strings.TrimSpace(f.Path) == "" {
			return fwra.New(fwra.ContractMisuse, "CommitManagedFiles: empty path")
		}
		if !isManagedFilePath(f.Path) {
			return fwra.New(fwra.ContractMisuse,
				"CommitManagedFiles: path "+f.Path+" is not an aiarch-managed file (must be under "+workflowPathPrefix+", a clean path under "+claudePathPrefix+", or a scaffold root: go.mod / aiarch_method_test.go / internal/.gitkeep)")
		}
		if len(f.Content) == 0 {
			return fwra.New(fwra.ContractMisuse, "CommitManagedFiles: empty content for "+f.Path)
		}
	}
	return nil
}

// SyncManagedScaffold is the CONTRACT op (B5) promoting the former free-function
// composition helper sourcecontrol.SyncManagedScaffold (agenticdesign.go) onto the
// generated SourceControlAccess interface. It converges the seated design workflow
// (aiarch-design.yml on the repo's default branch) onto the CURRENT template
// rendering — the managed-scaffold sync the design Managers run before every
// design-job dispatch: drifted → one refresh commit naming the new state-MCP pin
// (changed=true); already current → no commit (changed=false). The body is a
// LITERAL delegation to the free function, which stays the single owner of the
// converge semantics (template rendering, sync message, drift report): on this
// concrete access the free function's managedFileSyncer type-assertion resolves
// to (*access).SyncManagedFiles and RailAppSlug reads a.appSlug via AppSlug(),
// so the delegation takes the exact optimized path with no duplicated logic to
// drift.
func (a *access) SyncManagedScaffold(rc fwra.Context, repo RepoRef, cred RepoCredential) (bool, error) {
	return SyncManagedScaffold(rc.Context, a, repo, cred)
}

// asFwraError returns the underlying *fwra.Error or nil.
func asFwraError(err error) *fwra.Error {
	var fe *fwra.Error
	if errors.As(err, &fe) {
		return fe
	}
	return nil
}

// RepoRefForProject reconstructs the opaque RepoRef of the per-project repo this
// RA would have provisioned for (account, projectID) WITHOUT a wire call — it is a
// pure re-derivation of the SAME deterministic owner/repo encoding ProvisionProjectRepo
// returns ("account|owner/aiarch-<projectID>"). It exists so a repo-driving Manager's
// composition-root wiring can mint a project-scoped credential (GetInstallationToken)
// when it holds only the projectID, never reaching into this RA's private repo-name
// encoding from outside. Idempotency-anchored: the same project always resolves to the
// same ref. Empty account/projectID is a ContractMisuse.
func (a *access) RepoRefForProject(account AccountRef, projectID ProjectID) (RepoRef, error) {
	acct := a.resolveAccount(account)
	if acct == "" {
		return "", fwra.New(fwra.ContractMisuse, "RepoRefForProject: empty account")
	}
	if strings.TrimSpace(string(projectID)) == "" {
		return "", fwra.New(fwra.ContractMisuse, "RepoRefForProject: empty projectID")
	}
	fullName := acct + "/" + deterministicRepoName(projectID)
	return makeRepoRef(acct, fullName), nil
}

// GetInstallationTokenForProject mints (or serves the in-seam-cached) short-lived
// RepoCredential for the per-project repo of (account, projectID). It is a thin
// convenience over RepoRefForProject + GetInstallationToken: a repo-driving Manager's
// wiring frequently holds the projectID rather than a previously-returned RepoRef
// (e.g. when threading the credential into projectStateAccess on every head-state
// verb), and re-deriving the deterministic ref here keeps that encoding inside the RA.
func (a *access) GetInstallationTokenForProject(ctx context.Context, account AccountRef, projectID ProjectID) (RepoCredential, error) {
	repo, err := a.RepoRefForProject(account, projectID)
	if err != nil {
		return RepoCredential{}, err
	}
	// GetInstallationToken is now an RA-context verb; wrap the plain ctx into the
	// ResourceAccess call Context at this in-RA convenience seam (this helper is not
	// itself a contract op, so it keeps its plain-ctx signature for its callers).
	return a.GetInstallationToken(fwra.Context{Context: ctx}, repo)
}

// installationTokenForAccount mints an installation token for an account (used by
// the lifecycle write verbs, which are scoped to the account rather than a repo).
// It does not consult the per-repo cache (no RepoRef exists yet at provision time).
func (a *access) installationTokenForAccount(ctx context.Context, account string) (string, error) {
	id, err := a.client.FindInstallation(ctx, account)
	if err != nil {
		return "", err
	}
	token, _, err := a.client.MintInstallationToken(ctx, id)
	return token, err
}

// GetInstallationTokenForAccount mints a short-lived installation-scoped
// RepoCredential for `account` — a credential covering EVERY repo under the App
// installation, not one repo. It is the credential the catalog enumeration's
// per-project head-state reads run under (ListProjects fans a single installation
// token across all discovered project repos). Unlike the per-repo verbs it is not
// cached (it is not addressed by a RepoRef); the catalog read mints it once per call.
func (a *access) GetInstallationTokenForAccount(ctx context.Context, account AccountRef) (RepoCredential, error) {
	acct := a.resolveAccount(account)
	if acct == "" {
		return RepoCredential{}, fwra.New(fwra.ContractMisuse, "GetInstallationTokenForAccount: empty account")
	}
	id, err := a.client.FindInstallation(ctx, acct)
	if err != nil {
		return RepoCredential{}, err
	}
	token, expiresAt, err := a.client.MintInstallationToken(ctx, id)
	if err != nil {
		return RepoCredential{}, err
	}
	return RepoCredential{Bytes: []byte(token), ExpiresAt: expiresAt}, nil
}

// ---------------------------------------------------------------------------
// Contract #2 — IPullRequestRail.
// ---------------------------------------------------------------------------

// OpenBranch cuts `branch` from main. An existing branch is an idempotent success.
func (a *access) OpenBranch(rc fwra.Context, repo RepoRef, branch BranchName, cred RepoCredential) (BranchRef, error) {
	ctx := rc.Context
	_, fullName, err := a.requireRepoCred(repo, cred)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(branch)) == "" {
		return "", fwra.New(fwra.ContractMisuse, "OpenBranch: empty branch")
	}
	if _, err := a.client.CreateBranch(ctx, fullName, "main", string(branch), credStr(cred)); err != nil {
		return "", err
	}
	return BranchRef(string(branch)), nil
}

// OpenPullRequest proposes head→base into main. An existing open PR for the
// head→base pair is an idempotent success returning the existing ref.
func (a *access) OpenPullRequest(rc fwra.Context, repo RepoRef, spec PullRequestSpec, cred RepoCredential) (PullRequestRef, error) {
	ctx := rc.Context
	_, fullName, err := a.requireRepoCred(repo, cred)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(spec.Head)) == "" {
		return "", fwra.New(fwra.ContractMisuse, "OpenPullRequest: empty head")
	}
	base := string(spec.Base)
	if strings.TrimSpace(base) == "" {
		base = "main"
	}
	if string(spec.Head) == base {
		return "", fwra.New(fwra.ContractMisuse, "OpenPullRequest: head == base")
	}
	number, _, err := a.client.OpenPullRequest(ctx, fullName, string(spec.Head), base, spec.Title, spec.Body, credStr(cred))
	if err != nil {
		return "", err
	}
	return PullRequestRef(itoa(number)), nil
}

// GetPullRequestStatus reads the dumb reflection of CI-green + approvals.
func (a *access) GetPullRequestStatus(rc fwra.Context, repo RepoRef, pr PullRequestRef, cred RepoCredential) (PullRequestStatus, error) {
	ctx := rc.Context
	_, fullName, err := a.requireRepoCred(repo, cred)
	if err != nil {
		return PullRequestStatus{}, err
	}
	number, err := prNumber(pr)
	if err != nil {
		return PullRequestStatus{}, err
	}
	st, err := a.client.GetPullStatus(ctx, fullName, number, credStr(cred))
	if err != nil {
		return PullRequestStatus{}, err
	}
	return PullRequestStatus{
		CheckRollup:   mapRollup(st.Rollup),
		ApprovalCount: int64(st.ApprovalCount),
		Mergeable:     st.Mergeable,
	}, nil
}

// PostReview relays the in-app human architecture approval as a real PR review.
//
// SELF-APPROVAL DEGRADE (2026-07-06): when the session PR is authored by the App
// itself (every AMENDMENT PR — the App opens it via OpenPullRequest under its own
// installation token, unlike an initial-phase PR opened by the in-job claude[bot]
// action), GitHub structurally forbids the App from approving its own PR and returns
// 422 → fwra.ContractMisuse. That +1 is pure rail ceremony: the human architecture
// decision already came through the product-gate approval, so a forbidden self-approval
// must NOT be an error — it is a no-op success, mirroring the AdoptProjectRepo
// Auth-degrade above (degrade on ONE terminal kind, hard-error on every other).
//
// The check is deliberately narrowed to the SATELLITE call's ContractMisuse: the local
// requireRepoCred / prNumber validation returns its own ContractMisuse ABOVE this, so a
// genuine bad-argument programmer error still errors; only the wire 422 degrades. Within
// PostReview(APPROVE) with an aiarch-controlled request body, the reviews endpoint's only
// reachable 422 is the self-approval rejection.
//
// DETECTION — why kind, not author or body text: the pinned satellite (fwgithub v0.1.3)
// surfaces no PR author on any read seam (pullRequestDTO / PullStatus carry no user
// login), so an AppSlug()-vs-author comparison is impossible without a coordinated
// platform release; and ClassifyStatus maps the 422 to a bare ContractMisuse, DROPPING
// the GitHub "Can not approve your own pull request" body — so body-text matching is
// impossible too. The ContractMisuse kind is the only signal that reaches the RA.
func (a *access) PostReview(rc fwra.Context, repo RepoRef, pr PullRequestRef, review ReviewSubmission, cred RepoCredential) error {
	ctx := rc.Context
	_, fullName, err := a.requireRepoCred(repo, cred)
	if err != nil {
		return err
	}
	number, err := prNumber(pr)
	if err != nil {
		return err
	}
	if err := a.client.PostReview(ctx, fullName, number, reviewEvent(review.Verdict), review.Body, credStr(cred)); err != nil {
		if kindOfErr(err) != fwra.ContractMisuse {
			return err
		}
		slog.WarnContext(ctx,
			"PostReview: session PR is App-authored — GitHub forbids self-approval; skipping ceremonial +1, product-gate approval stands",
			"repo", fullName, "pr", number, "appSlug", a.appSlug, "cause", err.Error())
	}
	return nil
}

// MergePullRequest performs the gated merge. The when-to-merge authority is
// interventionEngine; this verb only performs. Already-merged is an idempotent
// success; not-mergeable / conflict surface as Conflict for the Manager to route.
func (a *access) MergePullRequest(rc fwra.Context, repo RepoRef, pr PullRequestRef, cred RepoCredential) (MergeResult, error) {
	ctx := rc.Context
	_, fullName, err := a.requireRepoCred(repo, cred)
	if err != nil {
		return MergeResult{}, err
	}
	number, err := prNumber(pr)
	if err != nil {
		return MergeResult{}, err
	}
	commit, alreadyMerged, err := a.client.MergePullRequest(ctx, fullName, number, credStr(cred))
	if err != nil {
		return MergeResult{}, err
	}
	if alreadyMerged {
		return MergeResult{Merged: true}, nil
	}
	return MergeResult{Commit: commit, Merged: true}, nil
}

// ---------------------------------------------------------------------------
// Internal helpers.
// ---------------------------------------------------------------------------

// ProjectRepo resolves the project's own repo: the catalog's name-as-identity ref
// ("account|account/<project>", RepoRefForProject under the configured default account) and
// its browsable web url on the forge's web host. It is a pure derivation — no IO — so a
// project the App has not yet adopted resolves like any other; whether the repo exists is the
// rail verbs' concern, as it was for the closure this verb replaces.
func (a *access) ProjectRepo(_ fwra.Context, projectID ProjectID) (ProjectRepoInfo, error) {
	ref, err := a.RepoRefForProject("", projectID)
	if err != nil {
		return ProjectRepoInfo{}, err
	}
	_, fullName, err := splitRepoRef(ref)
	if err != nil {
		return ProjectRepoInfo{}, err
	}
	return ProjectRepoInfo{Repo: ref, WebURL: a.webHost + "/" + fullName, Found: true}, nil
}

// githubWebHost maps a GitHub REST root onto the forge's WEB host: github.com's
// api.github.com root (and the empty default) is https://github.com; a GHES root drops its
// /api/v3 suffix; any other host is taken as the web host verbatim.
func githubWebHost(apiBaseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	switch base {
	case "", "https://api.github.com", "http://api.github.com":
		return "https://github.com"
	default:
		return strings.TrimSuffix(base, "/api/v3")
	}
}

// resolveAccount picks the caller-supplied account or falls back to the
// composition-root default.
func (a *access) resolveAccount(account AccountRef) string {
	if s := strings.TrimSpace(string(account)); s != "" {
		return s
	}
	return a.defaultAccount
}

// requireRepoCred validates a (repo, cred) pair common to every PR-rail verb and
// returns the decoded (account, fullName).
func (a *access) requireRepoCred(repo RepoRef, cred RepoCredential) (account, fullName string, err error) {
	if RepoRefIsZero(repo) {
		return "", "", fwra.New(fwra.ContractMisuse, "sourcecontrol: zero RepoRef")
	}
	if RepoCredentialIsZero(cred) {
		return "", "", fwra.New(fwra.ContractMisuse, "sourcecontrol: empty RepoCredential")
	}
	return splitRepoRef(repo)
}

func (a *access) cachedToken(key string) (cachedToken, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	tok, ok := a.tokenCache[key]
	if !ok {
		return cachedToken{}, false
	}
	if a.now().Add(tokenSafetyMargin).After(tok.expiresAt) {
		delete(a.tokenCache, key)
		return cachedToken{}, false
	}
	return tok, true
}

func (a *access) storeToken(key string, tok cachedToken) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokenCache[key] = tok
}

func credStr(cred RepoCredential) string { return string(cred.Bytes) }

func mapRollup(r fwgithub.CheckRollup) CheckState {
	switch r {
	case fwgithub.RollupSuccess:
		return CheckSuccess
	case fwgithub.RollupFailure:
		return CheckFailure
	case fwgithub.RollupPending: // the zero value
		return CheckPending
	default:
		return CheckPending
	}
}

func reviewEvent(v ReviewVerdict) string {
	switch v {
	case ReviewApprove:
		return "APPROVE"
	case ReviewRequestChanges:
		return "REQUEST_CHANGES"
	case ReviewComment: // non-deciding comment
		return "COMMENT"
	default:
		return "COMMENT"
	}
}

func prNumber(pr PullRequestRef) (int, error) {
	if PullRequestRefIsZero(pr) {
		return 0, fwra.New(fwra.ContractMisuse, "sourcecontrol: zero PullRequestRef")
	}
	n, err := strconv.Atoi(string(pr))
	if err != nil {
		return 0, fwra.New(fwra.ContractMisuse, "sourcecontrol: malformed PullRequestRef")
	}
	return n, nil
}

func itoa(n int) string { return strconv.Itoa(n) }

// agenticdesign.go supplies the aiarch-MANAGED project scaffold archistrator-server
// seats into each user project repo at project birth (CommitManagedFiles). Since the
// B4 delegation the scaffold is RENDERED by the platform method-assets module
// (methodassets.ScaffoldFiles) and wrapped here in the RA's provider-neutral
// ManagedFile value type; it comprises:
//
//   1. .github/workflows/aiarch-design.yml + aiarch-construct.yml — the
//      claude-code-action DESIGN and CONSTRUCTION workflows. They are COMMITTED by
//      the server (not hand-installed) and TEMPLATED with the configured GitHub App
//      slug so the claude-code-action step allow-lists that bot (allowed_bots) —
//      both workflows are ALWAYS workflow_dispatch'ed by the aiarch App (a Bot
//      actor), which the action refuses unless allow-listed. The slug varies per
//      deployment, so it is not hardcoded.
//   2. go.mod — `module <REPO_MODULE>` (github.com/<owner>/<repo>, derived from the
//      adopted RepoRef) + a go directive + `require github.com/mixofreality-studio/archistrator-platform/framework-go`
//      pinned to methodassets.FrameworkGoVersion, so a `go test` in the repo
//      resolves methodcheck.
//   3. internal/aiarch_arch_test.go, the Method gate: file layout, the public surface,
//      layering, and methodcheck.Check. It is a test file under internal/ so that
//      `go test ./internal/` and the `./internal/...` load pattern resolve from the first
//      commit (methodassets.ArchGatePath).
//   5. (REMOVED from the committed set — runtime materialization, founder-ratified
//      2026-07-17.) The full .claude agents/commands/skills tree + its seat manifest
//      — the PROMPT SURFACE the seated workflows' thin slash-command dispatch routes
//      into — is NO LONGER repo-committed into operated repos. Both seated workflows
//      materialize it into the RUNNER CHECKOUT at job start instead
//      (`aiarch-state-mcp seat-assets --dest .`), from the SAME pinned module
//      generation as the state-MCP binary (StateMcpModulePin is the provenance), so
//      the prompt surface can never drift from the validators. A legacy repo's
//      stale committed .claude copy is force-overwritten by that step (the render
//      runs after checkout and overwrites owned paths); proactive DELETION of
//      legacy committed .claude trees is a deliberate follow-up, not done here.
//
// This asset accessor lives DIRECTLY in the sourceControlAccess package (not a
// sub-package) on purpose: the rendered assets are consumed only by this RA's own
// frozen CommitManagedFiles verb and are wrapped in this RA's own ManagedFile value
// type, so they are part of the sourceControlAccess component, not a peer of it. A
// sub-package would classify as a SECOND ResourceAccess component and its import of
// the ManagedFile type would be a forbidden RA→RA sideways edge (the-method-layers);
// folding it in keeps a single, correctly-classified RA.
//
// It adds NO ResourceAccess verb and speaks NO GitHub wire lexicon: it is a pure
// asset accessor. The COMMIT is performed by the C-PM-Δ caller through the
// already-built CommitManagedFiles verb; the DISPATCH is performed by the design
// Managers (C-MSD-Δ / C-MPD-Δ) through the frozen
// agenticJobAccess.SubmitAgenticJob verb. The workflow_dispatch
// input names the workflow template declares are a CONTRACT with those Managers —
// see designs/aiarch/implementation/log/C-WF-DESIGN.md.

// The scaffold ASSETS themselves (both workflow templates, the go.mod / method-test
// templates, and the full .claude agents/commands/skills tree) live in the platform
// method-assets module (B4 delegation, 2026-07-13) — this RA no longer embeds or
// renders any template of its own. methodassets.ScaffoldFiles is the single rendering
// both the birth seat and the sync converge against, so the server, the materializer,
// and archistrator's own dogfood repo can never disagree about the target bytes.

// DesignWorkflowPath is the path under .github/workflows/ the DESIGN workflow is
// committed to. It satisfies the managed-file allowlist's .github/workflows/ prefix.
const DesignWorkflowPath = ".github/workflows/aiarch-design.yml"

// scaffoldManifestPath is the seat manifest methodassets.ScaffoldFiles emits alongside
// the .claude tree ({version, files[] sorted}, version == methodassets.Version()). The
// managed-scaffold sync FAST-PATH reads THIS ONE FILE off the repo and compares the
// version — NEVER the files list: a materializer-written manifest may transiently
// carry retained orphans (self-healing prune), so the list is not a stable fingerprint.
// Because it IS the currency fingerprint, putManagedFiles lands it in the SAME single
// atomic commit as every drifted content file (trees-API transport, 2026-07-17 —
// supersedes the F-QA2-36 manifest-last ordering): it can never assert a version whose
// content files did not land with it.
const scaffoldManifestPath = ".claude/.method-assets-manifest.json"

// GoModPath / MethodTestPath are the scaffold paths of the module and the Method gate. They
// MUST be on the managed-file allowlist (scaffoldRootPaths) so CommitManagedFiles accepts them.
const (
	GoModPath      = "go.mod"
	MethodTestPath = methodassets.ArchGatePath
)

// (The former GoVersion / FrameworkGoVersion consts were DELETED with the B4
// delegation: the seated go.mod's language + framework-go pins are owned by the
// method-assets module — methodassets.GoVersion / methodassets.FrameworkGoVersion —
// and version with the assets they template into.)

// StateMcpModulePath is the Go package path of the local stdio project-state MCP server
// the DESIGN workflow launches inside the GitHub Actions job (cmd/aiarch-state-mcp). The
// binary IS ProjectStateAccess code (agentic-managers spec §Construction application): it
// operates on the checked-out working tree and validates every drafted model through the
// SAME projectstate codec + methodcheck the server uses on read-back. It lives in the
// archistrator SERVER module (not framework-go) because it must reuse the strict codec in
// server/internal — a package only that module can import. The workflow obtains it the
// SAME way the seated go.mod scaffold obtains framework-go: `go install <path>@<pin>`
// resolved via GOPROXY (a published module), so it carries the identical trust/access
// profile. Since 2026-07-06 the workflow's REQUIRED `validate` job also runs this
// binary's `validate` subcommand as the Method-invariant PR gate (staleness-aware
// cross-artifact severity — the amendment-deadlock fix), so the gate's rule stack
// self-updates with this pin via the managed-scaffold sync.
const StateMcpModulePath = "github.com/mixofreality-studio/archistrator/server/cmd/aiarch-state-mcp"

// StateMcpModulePin is the version the workflow installs the state-MCP binary at. It must
// be a git ref GOPROXY can resolve for the PUBLIC archistrator repo — a full commit SHA
// (resolved to its pseudo-version), a tag (server/vX.Y.Z → the @vX.Y.Z form here), or a
// branch name.
//
// SOURCE OF TRUTH (managed-scaffold sync, 2026-07-06): this SOURCE CONSTANT is the single
// place the control plane declares which state-MCP binary generation its validators and
// prompts are compatible with. The RELEASE PROCESS updates it when the binary's codec /
// methodcheck rules change, in the same commit that changes them — the two can never
// version independently because they live in one module. It is a `var` (not `const`) so a
// release pipeline may also stamp it at build time via
// `-ldflags "-X .../sourcecontrol.StateMcpModulePin=<sha>"`; the in-source default below
// is what an unstamped build seats and syncs.
//
// A full SHA is pinned (NOT `@main`): GOPROXY caches branch→pseudo-version resolutions,
// so `@main` can silently serve a stale binary for hours — the exact drift class the
// managed-scaffold sync exists to eliminate. Seated workflow copies rendered with an
// older pin are refreshed by the design Managers' sync-on-dispatch (SyncManagedScaffold)
// before every design job, so a seated repo can no longer run against a pin this server's
// validators do not understand.
//
// TOOL-SURFACE COUPLING (F-QA2-23). The materialized method-assets prompts name
// aiarch-state MCP tools the agents must call; the binary installed AT THIS PIN is what
// registers them. When the prompts start referencing a NEW tool, this pin must move to a
// PUSHED commit whose binary registers it — otherwise every design/construction job
// bails on a nonexistent tool (the getCritique incident). The source-tree side is
// enforced by TestPromptSurfaceToolReferencesExistInRegistry
// (cmd/aiarch-state-mcp/promptsurface_test.go): a prompt-referenced tool must exist at
// HEAD, so a correct pin bump to a commit at-or-after the tool's introduction closes the
// skew. TestStateMcpPinIsFullCommitSHA (below, access_test.go) enforces the pin's shape.
var StateMcpModulePin = "6860bf684d9527da5919f0c7e1743c9ce2b6f2e5"

// NOTE (2026-06-15 correction): the embedded DESIGN workflow reads
// ${{ secrets.CLAUDE_CODE_OAUTH_TOKEN }} to authenticate claude-code-action, but that
// Actions secret is provisioned by the Claude Code GitHub App when the USER runs
// /install-github-app on their repo — aiarch does NOT seat it.

// managedScaffoldData maps the RA's repo coordinates onto methodassets.ScaffoldData —
// the SINGLE place the repo→render-context derivation lives. Under name-as-identity
// (A1 §10.1, deterministicRepoName is the identity map) the repo name IS the project
// id AND the display name, so all three fields derive from the one RepoRef.
// StateMcpModulePath / StateMcpModulePin stay SERVER-owned (the pin is
// ldflags-stampable) and are threaded into the module's rendering here.
func managedScaffoldData(repo RepoRef, appSlug string) (methodassets.ScaffoldData, error) {
	owner, name, err := RepoRefOwnerRepo(repo)
	if err != nil {
		return methodassets.ScaffoldData{}, err
	}
	return methodassets.ScaffoldData{
		ModulePath:            fmt.Sprintf("github.com/%s/%s", owner, name),
		AppSlug:               appSlug,
		ProjectID:             name,
		Owner:                 owner,
		Name:                  name,
		StateMcpModulePath:    StateMcpModulePath,
		StateMcpModuleVersion: StateMcpModulePin,
	}, nil
}

// renderManagedScaffold renders the REPO-COMMITTED managed scaffold via
// methodassets.ScaffoldFiles as a path-sorted []ManagedFile: the workflows, the tidied
// module, the Makefile and the Method gate. One deviation from the module's full rendering:
//
//   - the .claude tree + its seat manifest are EXCLUDED (runtime materialization,
//     founder-ratified 2026-07-17): operated repos do not commit the prompt
//     surface — the seated workflows render it into the runner checkout at job
//     start (`aiarch-state-mcp seat-assets --dest .`) from the SAME pinned module
//     generation as the state-MCP binary, so the pin is the provenance and a
//     committed copy cannot drift. (Legacy repos' already-committed .claude trees
//     are left in place — cleanup is a follow-up — and are force-overwritten in
//     the checkout by the workflow's post-checkout seat-assets step.)
func renderManagedScaffold(repo RepoRef, appSlug string) ([]ManagedFile, error) {
	data, err := managedScaffoldData(repo, appSlug)
	if err != nil {
		return nil, err
	}
	rendered, err := methodassets.ScaffoldFiles(data)
	if err != nil {
		return nil, fmt.Errorf("sourcecontrol: render managed scaffold: %w", err)
	}

	files := make([]ManagedFile, 0, len(rendered))
	for p, b := range rendered {
		if strings.HasPrefix(p, claudePathPrefix) {
			// Runtime-materialized by the workflows' seat-assets step, never
			// repo-committed (2026-07-17) — includes the seat manifest.
			continue
		}
		files = append(files, ManagedFile{Path: p, Content: b})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// DesignWorkflowFile returns the claude-code-action DESIGN workflow rendered with
// the configured App slug as a provider-neutral ManagedFile — EXACTLY the file the
// birth seat commits (the design workflow templates only the App slug + the
// state-MCP pins, never the repo coordinates, so it renders repo-independently).
// Exported (2026-07-06 managed-scaffold sync) as the stable single-file rendering
// anchor: seat, sync, and tests compare against this one rendering, so they can
// never disagree about the target bytes.
func DesignWorkflowFile(appSlug string) (ManagedFile, error) {
	rendered, err := methodassets.ScaffoldFiles(methodassets.ScaffoldData{
		AppSlug:               appSlug,
		StateMcpModulePath:    StateMcpModulePath,
		StateMcpModuleVersion: StateMcpModulePin,
	})
	if err != nil {
		return ManagedFile{}, fmt.Errorf("sourcecontrol: render design workflow: %w", err)
	}
	content, ok := rendered[DesignWorkflowPath]
	if !ok || len(content) == 0 {
		return ManagedFile{}, fmt.Errorf("sourcecontrol: methodassets scaffold is missing %s", DesignWorkflowPath)
	}
	return ManagedFile{Path: DesignWorkflowPath, Content: content}, nil
}

// ManagedScaffoldFiles returns the FULL aiarch-managed project scaffold bundle to
// seat at project birth: both agentic workflows (design + construct), the go-test
// module (go.mod + go.sum), the Makefile, and the Method gate under internal/. The C-PM-Δ
// caller hands the returned slice to CommitManagedFiles, which seats the whole set
// in one birth seat. (It deliberately does NOT include .aiarch/state/project.json —
// projectStateAccess.CreateProject owns seeding that. Nor, since the 2026-07-17
// runtime-materialization ratification, the .claude prompt surface — the seated
// workflows render it into the runner checkout per job via
// `aiarch-state-mcp seat-assets`; see renderManagedScaffold.)
//
// appSlug is the deployment's GitHub App slug (from the composition root). The caller
// reads it off the rail with RailAppSlug so it is never hardcoded. An EMPTY slug
// (unconfigured dev server) renders a design workflow without allowed_bots (a
// human-dispatched run still works) — but note the CONSTRUCT workflow templates the
// slug unguarded, so construction dispatch requires a configured slug.
//
// An empty/malformed RepoRef (owner/repo unresolvable) is a ContractMisuse the caller
// surfaces — the module path cannot be templated without the repo coordinates.
func ManagedScaffoldFiles(repo RepoRef, appSlug string) ([]ManagedFile, error) {
	return renderManagedScaffold(repo, appSlug)
}

// managedSyncFiles returns the SYNC-SCOPED subset of the managed scaffold — the
// seated workflows plus the server-owned policy roots (.golangci.yml lint
// baseline, Makefile.scenarios.mk scenario-test targets, the Method gate). go.mod /
// go.sum / Makefile are BIRTH-ONLY: they are user-evolved after birth (their
// requires) and re-seating them would destroy user content, so the sync never
// touches those roots. .golangci.yml is the
// opposite case — server-owned lint policy the seated go-checks workflow runs
// against, with no legitimate app-local edits — so it converges like the
// workflows do. The .claude prompt surface left this set with the 2026-07-17
// runtime-materialization ratification (it left the whole committed scaffold —
// see renderManagedScaffold): the workflows themselves materialize it into the
// runner checkout per job, so there is no committed prompt copy to converge.
func managedSyncFiles(repo RepoRef, appSlug string) ([]ManagedFile, error) {
	all, err := renderManagedScaffold(repo, appSlug)
	if err != nil {
		return nil, err
	}
	out := make([]ManagedFile, 0, len(all))
	for _, f := range all {
		if strings.HasPrefix(f.Path, workflowPathPrefix) || syncedScaffoldRoots[f.Path] {
			out = append(out, f)
		}
	}
	return out, nil
}

// syncManagedScaffoldMessage is the commit message a managed-scaffold SYNC commit
// carries (distinct from the birth-seat ManagedCommitMessage): it names the two
// generations the refreshed rendering carries — the method-assets module version
// (the .claude prompt surface) and the state-MCP pin (the workflows' validator
// binary) — so the repo history records exactly when the scaffold was brought
// current and to which generations.
func syncManagedScaffoldMessage() string {
	return fmt.Sprintf("aiarch: sync managed scaffold to method-assets@%s aiarch-state-mcp@%s",
		methodassets.Version(), StateMcpModulePin)
}

// managedFileSyncer is the OPTIONAL hand-written auxiliary sync surface a concrete
// SourceControlAccess may expose (the GitHub-backed access does — see
// (*access).SyncManagedFiles): the seat write with a caller-supplied commit message
// and an explicit drifted/converged report. Same discovery pattern as RailAppSlug.
type managedFileSyncer interface {
	SyncManagedFiles(ctx context.Context, repo RepoRef, files []ManagedFile, message string, cred RepoCredential) (CommitRef, bool, error)
}

// managedSyncMemo is the OPTIONAL per-process sync-verification memo a concrete
// SourceControlAccess may expose (the GitHub-backed access does — see
// (*access).ManagedScaffoldSynced): has THIS process already converged the FULL
// sync-scoped set for repo at this methodassets version? Same discovery pattern as
// managedFileSyncer.
//
// WHY (F-QA2-36, torn-state belt-and-braces): the seat manifest carries a version
// and a files list but NO per-file content hashes — so a manifest whose version
// matches cannot, by itself, prove the seated tree's CONTENT. A live repo
// (gtdapp) was torn exactly this way: an interrupted pre-fix sync wrote the manifest
// first, died mid-loop, and every later dispatch's version-only fast-path trusted
// the lying manifest and skipped the half-old tree forever. The memo makes the
// fast-path's trust EARNED per process: the first sync of a repo in a process
// lifetime always runs the full converge (byte-exact verification AND repair in one
// pass — since the trees-API transport, a current tree costs ONE recursive tree
// read, no commits), and only then may later syncs skip the tree on a
// manifest-version hit. A rail without the memo simply never takes the fast path.
// (The 2026-07-17 trees-API transport also made a NEW tear structurally impossible —
// the manifest lands in the same atomic commit as the content — so the memo now
// guards only pre-transport repos and out-of-band tampering.)
type managedSyncMemo interface {
	ManagedScaffoldSynced(repo RepoRef, version string) bool
	RecordManagedScaffoldSynced(repo RepoRef, version string)
}

// scaffoldSyncedThisProcess / recordScaffoldSynced adapt the optional memo surface:
// absent memo ⇒ never verified / record is a no-op.
func scaffoldSyncedThisProcess(rail SourceControlAccess, repo RepoRef) bool {
	m, ok := rail.(managedSyncMemo)
	return ok && m.ManagedScaffoldSynced(repo, methodassets.Version())
}

func recordScaffoldSynced(rail SourceControlAccess, repo RepoRef) {
	if m, ok := rail.(managedSyncMemo); ok {
		m.RecordManagedScaffoldSynced(repo, methodassets.Version())
	}
}

// SyncManagedScaffold ensures the SEATED scaffold — both agentic workflows
// (aiarch-design.yml + aiarch-construct.yml) on the repo's DEFAULT branch — matches
// the CURRENT methodassets rendering. It is the managed-scaffold sync the design
// Managers run BEFORE every design-job dispatch (2026-07-06; closes the
// CreateProject-seats-once drift: the birth seat's constant idempotency key means a
// seated copy was otherwise never refreshed, so server upgrades stranded live repos
// on stale prompts/pins the new validators reject).
//
// SINCE 2026-07-17 (runtime-materialization ratification) the sync set is the TWO
// WORKFLOW FILES ONLY: the .claude prompt surface is no longer repo-committed —
// the seated workflows render it into the runner checkout per job
// (`aiarch-state-mcp seat-assets`), so there is no committed prompt copy to
// converge. The .claude fast-path machinery below (memo + seated-manifest
// fingerprint) is therefore VESTIGIAL — with a workflows-only set both branches
// converge the identical files and the outcome is never wrong, it can only waste
// one manifest GET on legacy repos — and is EARMARKED for removal as a follow-up
// (kept now to avoid churning the converge surface a concurrent transport rework
// owns).
//
// FAST-PATH (B4; hardened for F-QA2-36; kept under the 2026-07-17 trees-API
// transport with UNCHANGED semantics): the sync may skip the .claude tree — but
// only when BOTH proofs hold:
//
//  1. THIS PROCESS has already converged the FULL sync set for this repo at this
//     methodassets version (managedSyncMemo) — byte-exact verification-and-repair,
//     which is what heals a repo torn by a pre-fix interrupted sync whose manifest
//     lies (the gtdapp incident: manifest written first, loop died mid-tree, every
//     version-only fast-path thereafter trusted it and the tear never self-healed);
//     AND
//  2. the seated .claude/.method-assets-manifest.json (ReadManagedFile) carries
//     exactly this server's methodassets pin — VERSION ONLY, never the files list
//     (a materializer-written manifest may transiently carry retained orphans) —
//     which catches cross-process drift the in-process memo cannot see. Since
//     putManagedFiles lands the manifest in the SAME atomic commit as the content
//     files, an interrupted converge leaves the old (or no) manifest behind and this
//     check misses until the converge completes.
//
// On both proofs the sync converges ONLY the two workflow files: their rendering
// also carries the SERVER-owned (ldflags-stampable) StateMcpModulePin, which the
// module version cannot fingerprint, so the workflows are always converged. Anything
// less — first sync of a process, or an absent/unreadable/mismatched manifest — takes
// the FULL seat: every sync-scoped file through the
// same putManagedFiles converge (a current file costs a read, never a commit).
//
// Either way the write is ONE tree-read compare + ONE atomic commit (trees-API
// transport; a byte-identical set short-circuits, no empty commits):
//   - anything drifted → a single commit under the sync message (naming both
//     generations), changed=true
//   - everything identical → NO commit, changed=false (a fast-path hit where the
//     workflows are also current is exactly this)
//
// SCOPE: the prompt surface ONLY (spec §5 amendment, 2026-07-13). The rest of the
// birth scaffold (go.mod / go.sum / Makefile) is BIRTH-ONLY —
// go.mod is user-evolved after birth (their requires) and re-seating it would destroy
// user content.
//
// When the concrete rail lacks the auxiliary sync surface (a test fake), it falls back
// to the FROZEN CommitManagedFiles verb — the identical converge semantics under the
// seat message — reporting changed=false (the frozen verb does not report drift).
// A sync error means the seated scaffold could not be proven current; the caller MUST
// fail the dispatch (never dispatch against a known-stale scaffold).
func SyncManagedScaffold(ctx context.Context, rail SourceControlAccess, repo RepoRef, cred RepoCredential) (bool, error) {
	if rail == nil {
		return false, fmt.Errorf("sourcecontrol: SyncManagedScaffold: nil rail")
	}
	files, err := managedSyncFiles(repo, RailAppSlug(rail))
	if err != nil {
		return false, err
	}
	files = gateArchTestByFramework(ctx, rail, repo, cred, files)
	fullSet := true
	// Memo first (free), manifest read second (one API call): a memo miss always
	// takes the full converge, so the manifest read would be wasted.
	if scaffoldSyncedThisProcess(rail, repo) && seatedManifestVersionCurrent(ctx, rail, repo, cred) {
		// Fast path: this process has verified the seated .claude tree byte-exact at
		// this version AND the manifest still fingerprints it current — converge only
		// the workflows (server-owned pins ride in them).
		workflows := files[:0]
		for _, f := range files {
			if strings.HasPrefix(f.Path, workflowPathPrefix) {
				workflows = append(workflows, f)
			}
		}
		files = workflows
		fullSet = false
	}
	if s, ok := rail.(managedFileSyncer); ok {
		_, changed, serr := s.SyncManagedFiles(ctx, repo, files, syncManagedScaffoldMessage(), cred)
		if serr == nil && fullSet {
			recordScaffoldSynced(rail, repo)
		}
		return changed, serr
	}
	_, err = rail.CommitManagedFiles(fwra.Context{Context: ctx}, repo, files, cred)
	if err == nil && fullSet {
		recordScaffoldSynced(rail, repo)
	}
	return false, err
}

// minArchGateFrameworkGo is the first framework-go whose arch package has CheckAntiGamingLayout,
// which the arch test the scaffold now renders calls. An app pinned below it cannot compile that
// test.
const minArchGateFrameworkGo = "v0.70.0"

// frameworkGoModule is the framework-go module path an app's go.mod requires.
const frameworkGoModule = "github.com/mixofreality-studio/archistrator-platform/framework-go"

// gateArchTestByFramework drops methodassets.ArchGatePath from the sync set unless the app's
// go.mod (read off the default branch; the sync never writes it, go.mod is birth-only) requires
// framework-go at minArchGateFrameworkGo or later. The sync converges the arch test on every
// dispatch, but the app's pin moves only when the app moves it, so an app pinned below the version
// the rendered test calls into would be handed a test that does not compile; it keeps the one it
// has. A go.mod that cannot be read or does not name framework-go proves nothing, so it is held
// back too. Every other synced file is unchanged.
func gateArchTestByFramework(ctx context.Context, rail SourceControlAccess, repo RepoRef, cred RepoCredential, files []ManagedFile) []ManagedFile {
	if !slices.ContainsFunc(files, func(f ManagedFile) bool { return f.Path == methodassets.ArchGatePath }) {
		return files
	}
	if read, err := rail.ReadManagedFile(fwra.Context{Context: ctx}, repo, "go.mod", cred); err == nil && read.Found && requiresFrameworkGoAtLeast(string(read.Content), minArchGateFrameworkGo) {
		return files
	}
	out := make([]ManagedFile, 0, len(files))
	for _, f := range files {
		if f.Path != methodassets.ArchGatePath {
			out = append(out, f)
		}
	}
	return out
}

// requiresFrameworkGoAtLeast reports whether gomod requires frameworkGoModule at floor or later
// (major.minor.patch; a pre-release or build suffix is ignored).
func requiresFrameworkGoAtLeast(gomod, floor string) bool {
	want, ok := parseSemver(floor)
	if !ok {
		return false
	}
	for _, line := range strings.Split(gomod, "\n") {
		line, _, _ = strings.Cut(line, "//")
		fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "require"))
		if len(fields) != 2 || fields[0] != frameworkGoModule {
			continue
		}
		if got, ok := parseSemver(fields[1]); ok {
			return compareSemver(got, want) >= 0
		}
	}
	return false
}

func parseSemver(v string) ([3]int, bool) {
	var out [3]int
	v, ok := strings.CutPrefix(v, "v")
	if !ok {
		return out, false
	}
	v, _, _ = strings.Cut(v, "-")
	v, _, _ = strings.Cut(v, "+")
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func compareSemver(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// seatedManifestVersionCurrent reports whether the SEATED scaffold manifest can be
// read AND carries exactly this server's methodassets version. Any failure to prove
// currency — a read error, a missing manifest (pre-B4 repos), or a
// corrupt/mismatched document — answers false, and the caller converges the full
// sync set instead (which is always correct, just slower). The comparison is
// VERSION ONLY by design; see SyncManagedScaffold.
func seatedManifestVersionCurrent(ctx context.Context, rail SourceControlAccess, repo RepoRef, cred RepoCredential) bool {
	read, err := rail.ReadManagedFile(fwra.Context{Context: ctx}, repo, scaffoldManifestPath, cred)
	if err != nil || !read.Found {
		return false
	}
	var m struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(read.Content, &m) != nil {
		return false
	}
	return m.Version != "" && m.Version == methodassets.Version()
}

// RailAppSlug reads the configured GitHub App slug off a SourceControlAccess when the
// concrete implementation exposes it (the GitHub-backed access does — see
// (*access).AppSlug). A rail that does not — e.g. a test fake or a repo-less dev
// server (nil rail) — yields "" so the seated design workflow omits allowed_bots (a
// human-dispatched run still works). This keeps the slug's source of truth inside the
// RA: the birth-scaffold caller obtains it FROM the rail rather than threading it
// through the Manager's generated constructor.
func RailAppSlug(rail SourceControlAccess) string {
	if p, ok := rail.(interface{ AppSlug() string }); ok {
		return p.AppSlug()
	}
	return ""
}

// behavior.go carries the FREE-FUNCTION behaviour of the named-scalar / enum /
// struct value types in this component's contract — the established "behavioral
// value type → generated scalar + free functions" pattern (same as
// durableexecution's ExecutionHandle/ExecutionStatus and agenticjob's
// PipelineHandle/PipelinePhase/RepoTarget). The opaque-handle value types
// (RepoRef, CommitRef, BranchRef, PullRequestRef) are generated as
// $def named scalars (contract.gen.go); the RepoCredential struct + the CheckState
// enum are generated as a struct / enum. Their methods would not survive codegen,
// so they live here as free functions the impl + callers call. The opaque token
// the impl packs IS the string value, so the handle behaviour is a thin, parse-free
// pass over that value.

// ---------------------------------------------------------------------------
// RepoRef behaviour (free functions over the generated named scalar).
// ---------------------------------------------------------------------------

// RepoRefString returns the canonical printable form.
func RepoRefString(r RepoRef) string { return string(r) }

// RepoRefEqual reports value equality of two repo refs.
func RepoRefEqual(a, b RepoRef) bool { return a == b }

// RepoRefIsZero reports whether the ref addresses no repo.
func RepoRefIsZero(r RepoRef) bool { return r == "" }

// RepoRefFromString reconstructs a RepoRef from the exact RepoRefString form a
// prior AdoptProjectRepo returned (a Manager re-materialising a persisted handle).
// Pure value reconstruction; a malformed ref is rejected by the verb that consumes
// it.
func RepoRefFromString(s string) RepoRef { return RepoRef(s) }

// RepoRefOwnerRepo decodes the RepoRef into its provider owner + repo coordinates —
// the ONLY public accessor of the otherwise-opaque owner/repo encoding. It exists
// so a caller that must address the repo on a DIFFERENT infrastructure port than
// this RA (the per-project-design-dispatch: the agenticJobAccess seam
// dispatches the agentic DESIGN job to the per-project repo) can resolve the
// owner/repo WITHOUT re-implementing this RA's private RepoRef encoding. A malformed
// ref is a ContractMisuse the caller surfaces. This is the single seam where
// owner/repo leaves the RA, deliberately scoped to the cross-port dispatch target.
func RepoRefOwnerRepo(r RepoRef) (owner, repo string, err error) {
	_, fullName, serr := splitRepoRef(r)
	if serr != nil {
		return "", "", serr
	}
	o, n, ok := strings.Cut(fullName, "/")
	if !ok || o == "" || n == "" {
		return "", "", fwra.New(fwra.ContractMisuse, "sourcecontrol: RepoRef full name is not owner/repo")
	}
	return o, n, nil
}

// ---------------------------------------------------------------------------
// RepoCredential behaviour (free function over the generated struct).
// ---------------------------------------------------------------------------

// (RepoCredentialIsZero lives in sourcecontrol.go next to the type.)

// ---------------------------------------------------------------------------
// CommitRef behaviour (free functions over the generated named scalar).
// ---------------------------------------------------------------------------

// CommitRefString returns the canonical printable form.
func CommitRefString(c CommitRef) string { return string(c) }

// CommitRefIsZero reports whether the ref addresses no commit.
func CommitRefIsZero(c CommitRef) bool { return c == "" }

// ---------------------------------------------------------------------------
// BranchRef behaviour (free functions over the generated named scalar).
// ---------------------------------------------------------------------------

// BranchRefString returns the canonical printable form.
func BranchRefString(b BranchRef) string { return string(b) }

// BranchRefIsZero reports whether the ref addresses no branch.
func BranchRefIsZero(b BranchRef) bool { return b == "" }

// ---------------------------------------------------------------------------
// PullRequestRef behaviour (free functions over the generated named scalar).
// ---------------------------------------------------------------------------

// PullRequestRefString returns the canonical printable form.
func PullRequestRefString(p PullRequestRef) string { return string(p) }

// PullRequestRefEqual reports value equality of two PR refs.
func PullRequestRefEqual(a, b PullRequestRef) bool { return a == b }

// PullRequestRefIsZero reports whether the ref addresses no PR.
func PullRequestRefIsZero(p PullRequestRef) bool { return p == "" }

// PullRequestRefFromString reconstructs a PullRequestRef from a persisted
// PullRequestRefString form (a Manager re-materialising a handle across an Activity
// boundary).
func PullRequestRefFromString(s string) PullRequestRef { return PullRequestRef(s) }

// ---------------------------------------------------------------------------
// CheckState behaviour (free function over the generated enum).
// ---------------------------------------------------------------------------

var checkStateNames = map[CheckState]string{
	CheckPending: "Pending", CheckSuccess: "Success", CheckFailure: "Failure",
}

// CheckStateString returns the stable name (logs, audit). A free function
// because the generated contract type carries no methods.
func CheckStateString(s CheckState) string {
	if n, ok := checkStateNames[s]; ok {
		return n
	}
	return "Pending"
}

// ManagedCommitMessage is the commit message CommitManagedFiles uses when it seats
// the managed-file bundle at project birth. One bundle, one message.
const ManagedCommitMessage = "chore(aiarch): seat aiarch-managed project scaffold (design workflow + go-test gate)"

// RepoCredential.Bytes is the opaque bearer secret; every consuming seam presents
// it, never parses it, and treats it as write-only (never logged/persisted).

// RepoCredentialIsZero reports whether the credential is empty.
func RepoCredentialIsZero(c RepoCredential) bool { return len(c.Bytes) == 0 }

// Error is the shared ResourceAccess error model (framework-go), re-exported as an
// alias so this component reads in its own terms while every RA shares one fixed
// enum. The contract's logical error vocabulary maps onto the shared kinds:
//
//   - Transient      → fwra.Transient        (retryable: github 5xx / network blip / rate-limit)
//   - Auth           → fwra.Auth             (terminal: App JWT rejected / installation revoked /
//     insufficient permission — incl. missing contents:write)
//   - NotFound       → fwra.NotFound         (terminal: app not installed / repo not under the installation
//     ["NotUnderInstallation"] / unknown repo|branch|PR)
//   - Conflict       → fwra.Conflict         (the merge rail's not-mergeable; the ONE retryable Conflict is
//     commitManagedFiles' concurrent-write race, Retryable overridden true. adoptProjectRepo never
//     returns Conflict — adopt succeeds regardless of repo content.)
//   - ContractMisuse → fwra.ContractMisuse   (terminal: empty AccountRef/RepoName/RepoRef / empty fileset /
//     a managed-file path off the allowlist (.github/workflows/ or a scaffold root) / zero cred / bad input)
//
// AdoptProjectRepo maps only "repo not reachable under the installation" to
// NotFound (surfaced as "NotUnderInstallation", terminal); an existing
// .aiarch/state is RESUMED by projectStateAccess.createProject. AlreadyMerged
// (mergePullRequest) and the PR-rail already-exists (openBranch / openPullRequest)
// map to SUCCESS inside the seam (framework-go has no AlreadyExists kind — the
// idempotent-success path returns the existing handle).
type Error = fwra.Error

// variant.go holds the deployment VARIANT CONSTRUCTOR for sourceControlAccess —
// the composition-root policy that used to live in cmd/server (buildSourceControl)
// folded into the owning package. The shared *fwgithub.AppClient satellite stays
// OUTSIDE (built once at the composition root and shared with
// constructionPipeline / artifactAccess); the variant takes it in.
//
// NewGitHubSourceControl returns BOTH published surfaces the composition root wires:
//   - CatalogAccess: the catalog/locator/token surface the projectStateAccess
//     git cred minter + catalog (CLOUD profile) consume;
//   - SourceControlAccess: the generated interface the design Managers' adapters + the
//     PR-rail consume.
//
// The unexported impl satisfies both, so the catalog surface is a type-assertion of the
// generated interface — folded here so the assertion is no longer a caller concern.

// NewGitHubSourceControl builds the GitHub-App-backed sourceControlAccess over the shared
// *fwgithub.AppClient and returns both published surfaces (catalog + generated interface).
// apiBaseURL is the REST root the client was built against (empty == github.com); the access
// derives the forge's web host from it for ProjectRepo's browsable url.
func NewGitHubSourceControl(client *fwgithub.AppClient, account, appSlug, apiBaseURL string, repoPrivate bool) (CatalogAccess, SourceControlAccess, error) {
	scAccess, err := NewGitHubSourceControlAccess(client, account, appSlug, repoPrivate)
	if err != nil {
		return nil, nil, err
	}
	scConcrete := scAccess.(*access)
	scConcrete.webHost = githubWebHost(apiBaseURL)
	return scConcrete, scConcrete, nil
}

// ===========================================================================
// GITLOCAL REALISATION (F-R3 local design PR rail). Logically its own file
// (gitlocalsourcecontrol.go) but kept in this component's single impl file per the
// layer file-layout standard (one <component>access.go). See its header below.
// ===========================================================================

// gitlocalsourcecontrol.go is the LOCAL-GIT realisation of the SourceControlAccess port
// (F-R3 local design PR rail) — the THIRD arm alongside the GitHub-backed realisation
// (sourcecontrolaccess.go) and any dry-run stub. It backs the design managers' branch /
// PR / review / merge lifecycle when the project runs on the LOCAL profile (a file:// bare
// repo, the SAME one the projectstate GitStore + the agenticjob local executor
// operate on), with NO GitHub App, NO network, and NO PR store.
//
// WHY IT EXISTS: on the local profile the cloud PR rail is unavailable (no GitHub App,
// no Actions, no PR objects), yet the design spine still wants a branch-backed session
// lifecycle — draft onto a session branch, gate on checks+mergeable, then merge to main.
// This realisation provides that entirely over LOCAL git mechanics (throwaway clone +
// push + merge --no-ff + branch delete), the SAME primitives agenticjob's
// mergeActivityBranch + the projectstate GitStore already use. A local "PR" is not a
// stored object — it is a pure git construct (a head branch proposed into main), so the
// PullRequestRef deterministically ENCODES the head branch ("local#<head>") and every
// PR verb re-derives the head from it; there is nothing to persist.
//
// OP-BY-OP LOCAL SEMANTICS (see each method):
//   - GetInstallationToken → a static dummy credential (never a real token; every verb
//     ignores cred — auth is the local filesystem).
//   - OpenBranch → create the branch off main if missing; idempotent no-op re-open.
//   - OpenPullRequest → return "local#<head>" (deterministic, idempotent on head).
//   - GetPullRequestStatus → CheckSuccess unconditionally (no local CI; the design job's
//     validators already ran in-process during drafting) + a REAL Mergeable computed by a
//     trial merge in a throwaway clone; ApprovalCount 0 (mergeOnApprove reads
//     CheckGreen+Mergeable only — coauthorartifact.go).
//   - PostReview → no-op success (the +1 is audit ceremony; provenance rides
//     CommitArtifactWithProvenance on main).
//   - MergePullRequest → merge head→main --no-ff, push, delete the branch; already-merged
//     is delete-only idempotent re-entry; a conflict is an honest fwra.Conflict with
//     NOTHING pushed (the manager's F80c reconcile + re-approve path then applies).
//   - SyncManagedScaffold → (false, nil) no-op (the local executor seats .claude itself).
//   - Birth ops (CreateProject, rail non-nil): AdoptProjectRepo returns the deterministic
//     local RepoRef (the shared repo already exists); CommitManagedFiles seats the managed
//     files onto main in one commit (idempotent: a converged bundle writes nothing), so a
//     ReadManagedFile reads back what the birth seated, as on GitHub.
//
// DUPLICATED GIT HELPERS: the tiny `git` subprocess plumbing below is deliberately
// re-implemented rather than shared with agenticjob (an RA may not import a
// sibling RA — NoSideways), the SAME accepted-duplication precedent that file's own
// header cites.

const (
	// gitLocalMainBranch is the default branch every session branch forks from and merges
	// into — the SAME "main" convention the GitStore + local executor fix.
	gitLocalMainBranch = "main"
	// gitLocalAccount is the synthetic account login stamped into the local RepoRef
	// ("local|local/<projectID>"), so the ref decodes cleanly through RepoRefOwnerRepo /
	// designRepoTarget exactly as a GitHub "owner|owner/repo" ref does.
	gitLocalAccount = "local"
	// gitLocalPRPrefix encodes a local "PR" as its head branch: "local#<head>". A local PR
	// has no stored object, so this deterministic ref IS the PR — idempotent on head, and
	// every PR verb re-derives the head from it.
	gitLocalPRPrefix = "local#"
	// gitLocalCredentialToken is the opaque bytes of the dummy credential
	// GetInstallationToken returns. It is never presented to any real service — local git
	// auth is the filesystem — but must be non-empty so RepoCredentialIsZero is false.
	gitLocalCredentialToken = "local"
)

// gitLocalFarExpiry is the ExpiresAt on the dummy credential — deliberately far in the
// future so the spine's token-refresh check never fires (the local credential never
// expires; there is nothing to re-mint).
var gitLocalFarExpiry = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// gitLocalAccess is the concrete local-git SourceControlAccess. It holds only the shared
// repo URL. Every op works in a throwaway clone of its own; the ones that PUSH (seat,
// branch open, merge) run clone → push inside fwgithub.PushLocal, the process-wide
// per-repo lock every in-process writer of that repo shares (FIX-002, INTERIM — see
// docs/bugs/2026-10-18-fix-002-interim-push-lock.md). The repo is the one `archistrator
// init` makes, main checked out with updateInstead, where a push that loses a race
// leaves staged changes behind and wedges every later push. A private mutex here
// serialised this instance only against itself; reads need no lock at all.
type gitLocalAccess struct {
	repoURL string
}

var _ SourceControlAccess = (*gitLocalAccess)(nil)

// NewGitLocalSourceControlAccess builds the local-git SourceControlAccess over the shared
// repo at repoURL (a file:// bare repo or plain path — the SAME value the projectstate
// GitStore + the agenticjob local executor are configured with). Like the other
// GitLocal* variant constructors (projectstate.NewGitLocalProjectStateAccess) it panics on
// a misconfiguration the composition root cannot recover from (empty repoURL), rather than
// threading an error through the variant-constructor signature.
func NewGitLocalSourceControlAccess(repoURL string) SourceControlAccess {
	repoURL = strings.TrimSpace(repoURL)
	if repoURL == "" {
		panic("sourcecontrol.NewGitLocalSourceControlAccess: empty repoURL")
	}
	return &gitLocalAccess{repoURL: repoURL}
}

// GitLocalRepoRefForProject mints the deterministic local RepoRef for a project —
// "local|local/<projectID>" (account "local", full name "local/<projectID>"). It is a PURE
// resolver (no IO) so the composition-root Repo resolvers can derive the ref for a project
// without an AdoptProjectRepo round-trip, and it decodes cleanly through RepoRefOwnerRepo →
// (owner "local", repo "<projectID>") exactly as designRepoTarget expects.
func GitLocalRepoRefForProject(projectID ProjectID) RepoRef {
	return makeRepoRef(gitLocalAccount, gitLocalAccount+"/"+string(projectID))
}

// ---------------------------------------------------------------------------
// Credential + birth ops.
// ---------------------------------------------------------------------------

// GetInstallationToken returns a STATIC dummy credential. There is no installation and no
// token minting locally — auth is the filesystem — so this hands back non-empty opaque
// bytes with a far-future expiry, which every verb below ignores.
func (a *gitLocalAccess) GetInstallationToken(_ fwra.Context, repo RepoRef) (RepoCredential, error) {
	if RepoRefIsZero(repo) {
		return RepoCredential{}, fwra.New(fwra.ContractMisuse, "gitlocal GetInstallationToken: zero RepoRef")
	}
	return RepoCredential{Bytes: []byte(gitLocalCredentialToken), ExpiresAt: gitLocalFarExpiry}, nil
}

// ProjectRepo resolves every project to its deterministic local RepoRef — the venue the local
// design rail's branch → PR → merge lifecycle runs against. A filesystem venue has no web host,
// so WebURL is empty and the Manager composes no pull-request link for it.
func (a *gitLocalAccess) ProjectRepo(_ fwra.Context, projectID ProjectID) (ProjectRepoInfo, error) {
	if strings.TrimSpace(string(projectID)) == "" {
		return ProjectRepoInfo{}, fwra.New(fwra.ContractMisuse, "gitlocal ProjectRepo: empty projectID")
	}
	return ProjectRepoInfo{Repo: GitLocalRepoRefForProject(projectID), Found: true}, nil
}

// AdoptProjectRepo returns the deterministic local RepoRef for the project. The shared
// repo already EXISTS (it is the configured local repo the GitStore/executor use), so there
// is nothing to create or probe — only the name-as-identity RepoName (== projectID) is
// validated and mapped to the ref GitLocalRepoRefForProject would mint.
func (a *gitLocalAccess) AdoptProjectRepo(_ fwra.Context, spec RepoAdoptionSpec) (RepoRef, error) {
	name := strings.TrimSpace(spec.RepoName)
	if name == "" {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal AdoptProjectRepo: empty RepoName")
	}
	return GitLocalRepoRefForProject(ProjectID(name)), nil
}

// CommitManagedFiles seats the managed files onto the shared repo's main in ONE commit
// (throwaway clone + commit + push) — the local twin of the GitHub realisation's atomic
// trees-API seat, honouring the same contract: the same allowlist gatekeeper rejects the
// whole bundle before any write, the commit carries the same birth-seat message, and a
// bundle already byte-identical on main writes nothing and returns main's tip (an
// idempotent re-seat). The returned CommitRef is the resulting (or converged) tip SHA.
//
// The writes go through an os.Root over the clone, so a path that rides the allowlist's
// .github/workflows/ prefix with a ".." segment cannot escape the working tree. A push
// rejected because main moved under the clone is the seam's one retryable Conflict
// (retry re-reads main), exactly as the GitHub ref race is.
func (a *gitLocalAccess) CommitManagedFiles(rc fwra.Context, repo RepoRef, files []ManagedFile, _ RepoCredential) (CommitRef, error) {
	if RepoRefIsZero(repo) {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal CommitManagedFiles: zero RepoRef")
	}
	if len(files) == 0 {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal CommitManagedFiles: empty fileset")
	}
	if err := validateManagedFileSet(files); err != nil {
		return "", err
	}
	var commit CommitRef
	err := fwgithub.PushLocal(rc, a.repoURL, func() error {
		var cerr error
		commit, cerr = a.seatManagedFiles(files)
		return cerr
	})
	return commit, gitLocalLockedErr("CommitManagedFiles", err)
}

// seatManagedFiles is CommitManagedFiles' clone → write → commit → push, run under the
// shared repo's push lock.
func (a *gitLocalAccess) seatManagedFiles(files []ManagedFile) (CommitRef, error) {
	cloneDir, cleanup, err := a.cloneMain()
	if err != nil {
		return "", err
	}
	defer cleanup()

	if err := writeManagedFiles(cloneDir, files); err != nil {
		return "", err
	}
	// The paths reach `git add` as a NUL-separated pathspec file, never as argv: no
	// caller-supplied path is ever parsed by git as an option.
	pathspec := make([]byte, 0, len(files)*32)
	for _, f := range files {
		pathspec = append(pathspec, f.Path...)
		pathspec = append(pathspec, 0)
	}
	if err := writeGitLocalScratch(cloneDir, gitLocalPathspecFile, pathspec); err != nil {
		return "", err
	}
	if out, aerr := gitLocalExec(cloneDir, exec.Command("git", "add", "--pathspec-from-file="+gitLocalPathspecFile, "--pathspec-file-nul")); aerr != nil {
		return "", fwra.Wrap(fwra.Infrastructure, aerr, "gitlocal CommitManagedFiles: stage failed: "+strings.TrimSpace(out))
	}
	// Converged: nothing staged differs from main → no commit; main's tip is the handle.
	if _, derr := gitLocalExec(cloneDir, exec.Command("git", "diff", "--cached", "--quiet")); derr == nil {
		sha, herr := gitLocalHeadSHA(cloneDir)
		return CommitRef(sha), herr
	}
	if out, cerr := gitLocalExec(cloneDir, exec.Command("git", "-c", "user.name=aiarch", "-c", "user.email=aiarch@local",
		"commit", "-m", ManagedCommitMessage)); cerr != nil {
		return "", fwra.Wrap(fwra.Infrastructure, cerr, "gitlocal CommitManagedFiles: commit failed: "+strings.TrimSpace(out))
	}
	if out, perr := gitLocalExec(cloneDir, exec.Command("git", "push", "origin", gitLocalMainBranch)); perr != nil {
		if strings.Contains(out, "[rejected]") {
			fe := fwra.New(fwra.Conflict, "gitlocal CommitManagedFiles: "+gitLocalMainBranch+" moved during the seat; nothing pushed")
			fe.Retryable = true
			return "", fe
		}
		return "", fwra.Wrap(fwra.Infrastructure, perr, "gitlocal CommitManagedFiles: push failed: "+strings.TrimSpace(out))
	}
	sha, err := gitLocalHeadSHA(cloneDir)
	return CommitRef(sha), err
}

// writeManagedFiles writes every allowlist-validated managed file into the clone,
// confined to it by an os.Root.
func writeManagedFiles(cloneDir string, files []ManagedFile) error {
	root, err := os.OpenRoot(cloneDir)
	if err != nil {
		return fwra.Wrap(fwra.Infrastructure, err, "gitlocal CommitManagedFiles: open clone")
	}
	defer func() { _ = root.Close() }()
	for _, f := range files {
		if dir := path.Dir(f.Path); dir != "." {
			if err := root.MkdirAll(dir, 0o750); err != nil {
				return fwra.Wrap(fwra.ContractMisuse, err, "gitlocal CommitManagedFiles: "+f.Path)
			}
		}
		if err := root.WriteFile(f.Path, f.Content, 0o600); err != nil {
			return fwra.Wrap(fwra.ContractMisuse, err, "gitlocal CommitManagedFiles: "+f.Path)
		}
	}
	return nil
}

// ReadManagedFile reads one aiarch-managed file off the shared repo's main, in a
// throwaway clone. A file nothing seated (the local executor materialises the .claude
// prompt surface into its worktree, never onto main) is Found=false, not an error. The
// same allowlist gatekeeper as the GitHub variant guards the path.
func (a *gitLocalAccess) ReadManagedFile(_ fwra.Context, repo RepoRef, p string, _ RepoCredential) (ManagedFileRead, error) {
	if RepoRefIsZero(repo) {
		return ManagedFileRead{}, fwra.New(fwra.ContractMisuse, "gitlocal ReadManagedFile: zero RepoRef")
	}
	if !isReadableFilePath(p) {
		return ManagedFileRead{}, fwra.New(fwra.ContractMisuse,
			"gitlocal ReadManagedFile: path "+p+" is not an aiarch-managed file")
	}
	cloneDir, cleanup, err := a.cloneMain()
	if err != nil {
		return ManagedFileRead{}, err
	}
	defer cleanup()
	content, rerr := fs.ReadFile(os.DirFS(cloneDir), p)
	if errors.Is(rerr, fs.ErrNotExist) {
		return ManagedFileRead{Found: false}, nil
	}
	if rerr != nil {
		return ManagedFileRead{}, fwra.Wrap(fwra.Infrastructure, rerr, "gitlocal ReadManagedFile: read "+p)
	}
	return ManagedFileRead{Content: content, Found: true}, nil
}

// SyncManagedScaffold is a no-op reporting NO drift/commit: the local executor materialises
// the .claude prompt surface itself (seat-assets), so there is no seated workflow file to
// converge here.
func (a *gitLocalAccess) SyncManagedScaffold(_ fwra.Context, repo RepoRef, _ RepoCredential) (bool, error) {
	if RepoRefIsZero(repo) {
		return false, fwra.New(fwra.ContractMisuse, "gitlocal SyncManagedScaffold: zero RepoRef")
	}
	return false, nil
}

// ---------------------------------------------------------------------------
// Branch / PR / review / merge lifecycle (over local git).
// ---------------------------------------------------------------------------

// OpenBranch creates branch off main if it does not yet exist; a re-open of an existing
// branch is an idempotent no-op success (mirroring the GitHub CreateBranch semantics the
// spine relies on). Performed in a throwaway clone: the branch ref is created at main's tip
// and pushed to the shared repo.
func (a *gitLocalAccess) OpenBranch(rc fwra.Context, repo RepoRef, branch BranchName, _ RepoCredential) (BranchRef, error) {
	if RepoRefIsZero(repo) {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal OpenBranch: zero RepoRef")
	}
	b := strings.TrimSpace(string(branch))
	if b == "" {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal OpenBranch: empty branch")
	}
	if !gitLocalValidBranch(b) {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal OpenBranch: "+b+" is not a valid branch name")
	}
	err := fwgithub.PushLocal(rc, a.repoURL, func() error {
		cloneDir, cleanup, err := a.cloneMain()
		if err != nil {
			return err
		}
		defer cleanup()
		clone, err := openGitLocalClone(cloneDir)
		if err != nil {
			return err
		}

		// Idempotent: the branch already exists in the shared repo → no-op success.
		if _, found, rerr := gitLocalRemoteBranch(clone, b); rerr != nil || found {
			return rerr
		}
		// Create off main: the clone's main is origin/main's tip; push it to the new ref.
		refspec := gitconfig.RefSpec(plumbing.NewBranchReferenceName(gitLocalMainBranch) + ":" + plumbing.NewBranchReferenceName(b))
		if perr := gitLocalPush(clone, refspec); perr != nil {
			return fwra.Wrap(fwra.Infrastructure, perr, "gitlocal OpenBranch: create branch "+b+" failed")
		}
		return nil
	})
	if err != nil {
		return "", gitLocalLockedErr("OpenBranch", err)
	}
	return BranchRef(b), nil
}

// OpenPullRequest returns a deterministic local PR ref encoding the head branch
// ("local#<head>"). A local PR has no stored object — it is the head branch proposed into
// base — so this is pure and idempotent on head; the title/body are LOGGED (audit), never
// persisted.
func (a *gitLocalAccess) OpenPullRequest(rc fwra.Context, repo RepoRef, spec PullRequestSpec, _ RepoCredential) (PullRequestRef, error) {
	if RepoRefIsZero(repo) {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal OpenPullRequest: zero RepoRef")
	}
	head := strings.TrimSpace(string(spec.Head))
	if head == "" {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal OpenPullRequest: empty head")
	}
	base := strings.TrimSpace(string(spec.Base))
	if base == "" {
		base = gitLocalMainBranch
	}
	if head == base {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal OpenPullRequest: head == base")
	}
	slog.InfoContext(logCtx(rc), "gitlocal OpenPullRequest (local PR = head branch; no PR object stored)",
		"repo", RepoRefString(repo), "head", head, "base", base, "title", spec.Title)
	return PullRequestRefFromString(gitLocalPRPrefix + head), nil
}

// GetPullRequestStatus reports the local rail's gate inputs. CheckRollup is CheckSuccess
// UNCONDITIONALLY: there is no local CI, and the design job's validators (putDraftModel's
// in-loop codec+methodcheck, and the aiarch-state-mcp `validate` the executor runs) already
// gated the draft IN-PROCESS before this read — so the required-check trust boundary is
// satisfied without a hosted check run. Mergeable is REAL, computed by a trial merge of the
// head into main in a throwaway clone. ApprovalCount is 0 (mergeOnApprove reads
// CheckGreen+Mergeable only; the approval +1 is ceremony relayed via PostReview).
func (a *gitLocalAccess) GetPullRequestStatus(_ fwra.Context, repo RepoRef, pr PullRequestRef, _ RepoCredential) (PullRequestStatus, error) {
	if RepoRefIsZero(repo) {
		return PullRequestStatus{}, fwra.New(fwra.ContractMisuse, "gitlocal GetPullRequestStatus: zero RepoRef")
	}
	head, err := gitLocalPRHead(pr)
	if err != nil {
		return PullRequestStatus{}, err
	}
	mergeable, err := a.trialMerge(head)
	if err != nil {
		return PullRequestStatus{}, err
	}
	return PullRequestStatus{CheckRollup: CheckSuccess, ApprovalCount: 0, Mergeable: mergeable}, nil
}

// PostReview is a no-op success. The human architecture approval already came through the
// product gate; the PR-review +1 is pure ceremony/audit relay with no local PR object to
// attach it to, and the durable provenance rides CommitArtifactWithProvenance on main.
func (a *gitLocalAccess) PostReview(_ fwra.Context, repo RepoRef, _ PullRequestRef, _ ReviewSubmission, _ RepoCredential) error {
	if RepoRefIsZero(repo) {
		return fwra.New(fwra.ContractMisuse, "gitlocal PostReview: zero RepoRef")
	}
	return nil
}

// MergePullRequest merges the PR's head branch into main with a real --no-ff merge commit
// and deletes the branch, in a throwaway clone + push. Already-merged (or already
// merged-and-deleted) is delete-only idempotent re-entry. A conflict is an honest
// fwra.Conflict with NOTHING pushed — the shared repo is untouched, so the manager's F80c
// reconcileDivergedBranch + re-approve path applies unchanged.
func (a *gitLocalAccess) MergePullRequest(rc fwra.Context, repo RepoRef, pr PullRequestRef, _ RepoCredential) (MergeResult, error) {
	if RepoRefIsZero(repo) {
		return MergeResult{}, fwra.New(fwra.ContractMisuse, "gitlocal MergePullRequest: zero RepoRef")
	}
	head, err := gitLocalPRHead(pr)
	if err != nil {
		return MergeResult{}, err
	}
	var commit string
	err = fwgithub.PushLocal(rc, a.repoURL, func() error {
		var merr error
		commit, merr = a.mergeHeadIntoMain(head)
		return merr
	})
	if err != nil {
		return MergeResult{}, gitLocalLockedErr("MergePullRequest", err)
	}
	return MergeResult{Commit: commit, Merged: true}, nil
}

// ---------------------------------------------------------------------------
// git plumbing (throwaway-clone + push mechanics — duplicated per NoSideways;
// mirrors agenticjob.mergeActivityBranch's style).
// ---------------------------------------------------------------------------

// gitLocalMergeRef is the fixed ref a merge reads the PR's head through: the head's tip
// is pinned here (go-git, from the clone's remote-tracking ref) before any `git merge`,
// so the branch name — caller-derived — never reaches git's argv.
const gitLocalMergeRef = "refs/aiarch/merge-head"

// gitLocalRemote is the throwaway clone's name for the shared repo.
const gitLocalRemote = "origin"

// gitLocalPathspecFile and gitLocalMergeMsgFile are clone-relative scratch files that
// carry caller-derived values (managed-file paths, the merge message naming the head) to
// git as file content rather than argv. Both live under the clone's .git, so neither is
// ever part of the working tree a commit stages.
const (
	gitLocalPathspecFile = ".git/AIARCH_PATHSPEC"
	gitLocalMergeMsgFile = ".git/AIARCH_MERGE_MSG"
)

// cloneMain materialises the shared repo's main in a throwaway temp dir and returns the
// clone dir + a cleanup func removing the whole temp tree. The clone is assembled rather
// than `git clone`d so the repo URL is configured through go-git, never git's argv: an
// empty repo, an origin remote fetching every branch to refs/remotes/origin/*, a fetch,
// and main checked out at origin/main. Any failure (repo absent / no main) is an
// Infrastructure error.
func (a *gitLocalAccess) cloneMain() (cloneDir string, cleanup func(), err error) {
	remoteURL, uerr := gitLocalRemoteURL(a.repoURL)
	if uerr != nil {
		return "", func() {}, uerr
	}
	parentDir, mkErr := os.MkdirTemp("", "aiarch-scm-*")
	if mkErr != nil {
		return "", func() {}, fwra.Wrap(fwra.Infrastructure, mkErr, "gitlocal: create work dir")
	}
	cleanup = func() { _ = os.RemoveAll(parentDir) }
	cloneDir = filepath.Join(parentDir, "clone")
	if err := os.Mkdir(cloneDir, 0o700); err != nil {
		cleanup()
		return "", func() {}, fwra.Wrap(fwra.Infrastructure, err, "gitlocal: create clone dir")
	}
	if out, ierr := gitLocalExec(cloneDir, exec.Command("git", "init", "--quiet")); ierr != nil {
		cleanup()
		return "", func() {}, fwra.Wrap(fwra.Infrastructure, ierr, "gitlocal: init clone failed: "+strings.TrimSpace(out))
	}
	repo, err := openGitLocalClone(cloneDir)
	if err != nil {
		cleanup()
		return "", func() {}, err
	}
	if _, rerr := repo.CreateRemote(&gitconfig.RemoteConfig{Name: gitLocalRemote, URLs: []string{remoteURL}}); rerr != nil {
		cleanup()
		return "", func() {}, fwra.Wrap(fwra.Infrastructure, rerr, "gitlocal: configure origin")
	}
	if out, ferr := gitLocalExec(cloneDir, exec.Command("git", "fetch", "--quiet", gitLocalRemote)); ferr != nil {
		cleanup()
		return "", func() {}, fwra.Wrap(fwra.Infrastructure, ferr, "gitlocal: clone failed: "+strings.TrimSpace(out))
	}
	if out, cerr := gitLocalExec(cloneDir, exec.Command("git", "checkout", "--quiet", "-B", gitLocalMainBranch,
		"refs/remotes/"+gitLocalRemote+"/"+gitLocalMainBranch)); cerr != nil {
		cleanup()
		return "", func() {}, fwra.Wrap(fwra.Infrastructure, cerr, "gitlocal: clone failed: no "+gitLocalMainBranch+": "+strings.TrimSpace(out))
	}
	return cloneDir, cleanup, nil
}

// gitLocalLockedErr passes through the typed error a locked op returned and types the one
// thing fwgithub.PushLocal adds of its own: the lock wait ending with the caller's ctx
// (cancelled or past its deadline) before the op ran. That is Infrastructure — nothing
// was read or written — and stays retryable, unlike a ContractMisuse would be.
func gitLocalLockedErr(op string, err error) error {
	var fe *fwra.Error
	if err == nil || errors.As(err, &fe) {
		return err
	}
	return fwra.Wrap(fwra.Infrastructure, err, "gitlocal "+op+": wait for the shared repo's push lock")
}

// gitLocalRemoteURL resolves the configured repo URL into the form the clone's origin
// carries. A URL (scheme://…) or an absolute path is used as is; a relative plain path
// is anchored to the process's working directory, the directory the composition root
// configured it against (the clone's own directory is not).
func gitLocalRemoteURL(repoURL string) (string, error) {
	if strings.Contains(repoURL, "://") || filepath.IsAbs(repoURL) {
		return repoURL, nil
	}
	abs, err := filepath.Abs(repoURL)
	if err != nil {
		return "", fwra.Wrap(fwra.Infrastructure, err, "gitlocal: resolve repo path "+repoURL)
	}
	return abs, nil
}

// openGitLocalClone opens a throwaway clone through go-git, for the reads and writes that
// name a caller-derived ref.
func openGitLocalClone(cloneDir string) (*git.Repository, error) {
	repo, err := git.PlainOpen(cloneDir)
	if err != nil {
		return nil, fwra.Wrap(fwra.Infrastructure, err, "gitlocal: open clone")
	}
	return repo, nil
}

// gitLocalRemoteBranch reports the shared repo's tip of branch, read from the clone's
// remote-tracking ref (refs/remotes/origin/<branch>); found=false when the branch does
// not exist there.
func gitLocalRemoteBranch(repo *git.Repository, branch string) (plumbing.Hash, bool, error) {
	ref, err := repo.Reference(plumbing.NewRemoteReferenceName(gitLocalRemote, branch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, false, nil
	}
	if err != nil {
		return plumbing.ZeroHash, false, fwra.Wrap(fwra.Infrastructure, err, "gitlocal: resolve "+branch)
	}
	return ref.Hash(), true, nil
}

// gitLocalPush pushes one refspec to the shared repo through go-git. A push with nothing
// to update is success.
func gitLocalPush(repo *git.Repository, refspec gitconfig.RefSpec) error {
	err := repo.Push(&git.PushOptions{RemoteName: gitLocalRemote, RefSpecs: []gitconfig.RefSpec{refspec}})
	if errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil
	}
	return err
}

// gitLocalDeleteBranch deletes branch from the shared repo.
func gitLocalDeleteBranch(repo *git.Repository, branch string) error {
	return gitLocalPush(repo, gitconfig.RefSpec(":"+plumbing.NewBranchReferenceName(branch)))
}

// gitLocalValidBranch reports whether name is a branch name git accepts
// (check-ref-format's rules for refs/heads/<name>, including no leading "-").
func gitLocalValidBranch(name string) bool {
	return plumbing.NewBranchReferenceName(name).Validate() == nil
}

// pinGitLocalMergeHead resolves head on the shared repo and pins its tip at
// gitLocalMergeRef in the clone; found=false when the head branch does not exist (merged
// and deleted, or never created).
func pinGitLocalMergeHead(cloneDir, head string) (bool, error) {
	repo, err := openGitLocalClone(cloneDir)
	if err != nil {
		return false, err
	}
	hash, found, err := gitLocalRemoteBranch(repo, head)
	if err != nil || !found {
		return false, err
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(gitLocalMergeRef, hash)); err != nil {
		return false, fwra.Wrap(fwra.Infrastructure, err, "gitlocal: pin "+head)
	}
	return true, nil
}

// gitLocalMergeHeadIsAncestor reports whether the pinned head is already contained in
// the clone's main.
func gitLocalMergeHeadIsAncestor(cloneDir string) bool {
	_, err := gitLocalExec(cloneDir, exec.Command("git", "merge-base", "--is-ancestor", gitLocalMergeRef, "HEAD"))
	return err == nil
}

// gitLocalAbortMerge abandons an in-progress merge, best-effort: the clone is thrown
// away regardless.
func gitLocalAbortMerge(cloneDir string) {
	_, _ = gitLocalExec(cloneDir, exec.Command("git", "merge", "--abort"))
}

// writeGitLocalScratch writes one of the clone's .git scratch files (name is
// clone-relative, e.g. gitLocalMergeMsgFile).
func writeGitLocalScratch(cloneDir, name string, content []byte) error {
	if err := os.WriteFile(filepath.Join(cloneDir, filepath.FromSlash(name)), content, 0o600); err != nil {
		return fwra.Wrap(fwra.Infrastructure, err, "gitlocal: write "+name)
	}
	return nil
}

// trialMerge reports whether head merges cleanly into main, computed by a --no-commit
// trial merge in a throwaway clone (aborted either way — the clone is discarded). A head
// already merged into main is trivially mergeable; a head that no longer exists (merged +
// deleted, or never created) is reported NOT mergeable rather than erroring, since it
// cannot be merged. Only an infrastructure fault (clone failure) returns an error.
func (a *gitLocalAccess) trialMerge(head string) (bool, error) {
	cloneDir, cleanup, err := a.cloneMain()
	if err != nil {
		return false, err
	}
	defer cleanup()

	found, err := pinGitLocalMergeHead(cloneDir, head)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil // head gone → nothing to merge
	}
	if gitLocalMergeHeadIsAncestor(cloneDir) {
		return true, nil // already merged → trivially mergeable
	}
	_, mErr := gitLocalExec(cloneDir, exec.Command("git", "-c", "user.name=aiarch", "-c", "user.email=aiarch@local",
		"merge", "--no-commit", "--no-ff", gitLocalMergeRef))
	gitLocalAbortMerge(cloneDir)
	return mErr == nil, nil
}

// mergeHeadIntoMain performs the real merge of head into main (throwaway clone + push +
// branch delete) and returns main's resulting tip SHA. Already-merged (ancestor, or
// already-deleted) is delete-only idempotent re-entry. A conflict is fwra.Conflict with
// nothing pushed; a clone/push/delete fault is Infrastructure.
func (a *gitLocalAccess) mergeHeadIntoMain(head string) (string, error) {
	cloneDir, cleanup, err := a.cloneMain()
	if err != nil {
		return "", err
	}
	defer cleanup()

	headExists, err := pinGitLocalMergeHead(cloneDir, head)
	if err != nil {
		return "", err
	}

	// Idempotent re-entry: the head was merged AND deleted by a prior successful call —
	// nothing to merge, main already carries the work.
	if !headExists {
		return gitLocalHeadSHA(cloneDir)
	}
	repo, err := openGitLocalClone(cloneDir)
	if err != nil {
		return "", err
	}

	// Already merged but the branch survived (a prior attempt merged then crashed before
	// the delete) → skip straight to the branch delete, no second merge commit.
	if gitLocalMergeHeadIsAncestor(cloneDir) {
		if derr := gitLocalDeleteBranch(repo, head); derr != nil {
			return "", fwra.Wrap(fwra.Infrastructure, derr, "gitlocal merge: already merged but branch delete failed")
		}
		return gitLocalHeadSHA(cloneDir)
	}

	// EARMARK (wedge #4, docs/bugs/2026-10-02-wedge4-state-doc-envelope.md): this
	// merge carries the SAME defect agenticjob's mergeActivityBranch was fixed for —
	// `.aiarch/state/project.json` stores the projectstate store's own `version` and
	// `updatedAt` bookkeeping inline, so two refs that both wrote the document always
	// conflict on those two lines and no --no-ff text merge can ever land. It is NOT
	// fixed here because this realisation is off the paid path (the local profile
	// finishes an activity through agenticjob's merge job, not through a local "PR"),
	// and the resolver cannot be shared: an RA may not import another RA (NoSideways),
	// and promoting it to a utility is a Method architecture change. trialMerge's
	// Mergeable verdict has the same blind spot. Fix both together with the shared
	// home, not by copying 200 lines.
	//
	// SAME EARMARK, SECOND DEFECT (wedge #7): the push below is a compare-and-swap on main
	// and a non-fast-forward rejection here is still a terminal Infrastructure fault, where
	// agenticjob's mergeActivityBranch now re-merges against the main that moved. The
	// classifier that fix reads git's rejection line with (pushRejectedStaleMain) cannot be
	// imported from here either — same NoSideways rule — so this realisation carries both
	// defects until the shared home exists. Off the paid path for the same reason.
	//
	// Real --no-ff merge with a pinned author identity (independent of host git config);
	// the message names the head, so it is read from a scratch file.
	if err := writeGitLocalScratch(cloneDir, gitLocalMergeMsgFile, []byte("aiarch: merge "+head+"\n")); err != nil {
		return "", err
	}
	mergeOut, mErr := gitLocalExec(cloneDir, exec.Command("git", "-c", "user.name=aiarch", "-c", "user.email=aiarch@local",
		"merge", "--no-ff", "-F", gitLocalMergeMsgFile, gitLocalMergeRef))
	if mErr != nil {
		gitLocalAbortMerge(cloneDir)
		if strings.Contains(mergeOut, "CONFLICT") {
			return "", fwra.New(fwra.Conflict, "gitlocal merge: conflict merging "+head+" into "+gitLocalMainBranch+"; nothing pushed")
		}
		return "", fwra.Wrap(fwra.Infrastructure, mErr, "gitlocal merge: merge of "+head+" failed: "+strings.TrimSpace(mergeOut))
	}
	if out, perr := gitLocalExec(cloneDir, exec.Command("git", "push", gitLocalRemote, gitLocalMainBranch)); perr != nil {
		return "", fwra.Wrap(fwra.Infrastructure, perr, "gitlocal merge: push of merged "+gitLocalMainBranch+" failed: "+strings.TrimSpace(out))
	}
	sha, err := gitLocalHeadSHA(cloneDir)
	if err != nil {
		return "", err
	}
	// The merge IS landed; a delete failure is recoverable — a retry takes the
	// already-merged delete-only path above.
	if derr := gitLocalDeleteBranch(repo, head); derr != nil {
		return "", fwra.Wrap(fwra.Infrastructure, derr, "gitlocal merge: merged but branch "+head+" could not be deleted")
	}
	return sha, nil
}

// gitLocalHeadSHA resolves the clone's current HEAD tip SHA (the landed merge commit, or
// main's tip on an idempotent re-entry).
func gitLocalHeadSHA(cloneDir string) (string, error) {
	out, err := gitLocalExec(cloneDir, exec.Command("git", "rev-parse", "HEAD"))
	if err != nil {
		return "", fwra.Wrap(fwra.Infrastructure, err, "gitlocal: rev-parse HEAD")
	}
	return strings.TrimSpace(out), nil
}

// gitLocalPRHead decodes the head branch from a local PullRequestRef ("local#<head>"). A
// ref that is not local-shaped, empty, or not a valid branch name is a caller
// pre-condition violation.
func gitLocalPRHead(pr PullRequestRef) (string, error) {
	head, ok := strings.CutPrefix(PullRequestRefString(pr), gitLocalPRPrefix)
	if !ok || strings.TrimSpace(head) == "" || !gitLocalValidBranch(head) {
		return "", fwra.New(fwra.ContractMisuse, "gitlocal: malformed local PullRequestRef "+PullRequestRefString(pr))
	}
	return head, nil
}

// gitLocalExec runs one git invocation in dir and wraps its combined output into the
// error on failure, for a debuggable diagnostic. Every invocation's argv is fixed at its
// call site: each caller-derived value (the repo URL, a branch name, a path, a message
// naming a branch) reaches git through go-git, the pinned gitLocalMergeRef, or a .git
// scratch file — never as an argument git could parse as an option.
func gitLocalExec(dir string, cmd *exec.Cmd) (string, error) {
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w: %s", strings.Join(cmd.Args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// logCtx returns the call's context.Context for structured logging, defaulting to
// context.Background when the RA context carries none.
func logCtx(rc fwra.Context) context.Context {
	if rc.Context != nil {
		return rc.Context
	}
	return context.Background()
}
