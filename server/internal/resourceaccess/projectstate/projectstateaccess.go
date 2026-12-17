// Package projectstate is the projectStateAccess component of the ResourceAccess
// layer — the git-as-DB port over the per-project repo's .aiarch/state/project.json,
// the single owner of all committed Method artifact slots (see gitstore notes below).
package projectstate

// gitstore.go is the GIT-JSON + REF-CAS realization of projectStateAccess
// (projectStateAccess.md §REWORK 2026-06-10, D-PA-R). It SUPERSEDES the Postgres
// head-state substrate: the Project aggregate is now serialized as JSON files in
// the per-project git repo under `.aiarch/state/`, optimistic concurrency is a git
// ref COMPARE-AND-SWAP (a non-fast-forward push → reload + retry) instead of a
// Postgres `version` column, and activity-retry idempotency is an in-repo
// committed `applied_mutations/<key>.json` file instead of a dedup table. The
// atomic business VERBS are unchanged but for the Manager-threaded
// `cred RepoCredential` parameter (REWORK.4); the typed Method models (§3) are
// unchanged; `Version`'s type/role are unchanged (its MEANING moved from a
// Postgres counter to an opaque per-aggregate state-commit token, REWORK.2).
//
// The raw git wire plumbing (clone / read-subtree / commit / CAS-push) lives in
// the github satellite's GitStore (framework-go-infrastructure-github/gitdata.go),
// per CustomerAppInfrastructure governance — this RA stays provider-opaque and
// names NO git lexeme (sha, ref, tree, branch) on its surface or returned types.
//
// LAYER DISCIPLINE: imports NO Temporal (expectedVersion/idempotencyKey/cred are
// ordinary parameters); calls NO sibling RA (the credential is threaded in by the
// Manager, never fetched from sourceControlAccess); the satellite is sanctioned
// infrastructure plumbing, not a ResourceAccess.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed" // uidialect.defs.json
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/big"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/appgen"
	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/clientgen"
	"github.com/mixofreality-studio/archistrator-platform/framework-go-app-generator/testgen"
	fwgithub "github.com/mixofreality-studio/archistrator-platform/framework-go-infrastructure-github"
	projectmodel "github.com/mixofreality-studio/archistrator-platform/framework-go-projectmodel"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/methodcheck"
	fwra "github.com/mixofreality-studio/archistrator-platform/framework-go/resourceaccess"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/scenario"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/testplan"
	"github.com/mixofreality-studio/archistrator-platform/framework-go/validate"
	methodassets "github.com/mixofreality-studio/archistrator-platform/method-assets"
)

// statePathPrefix is the reserved subtree under which aiarch's machine-state lives
// in the per-project repo, namespaced away from the human-facing construction
// outputs artifactAccess writes elsewhere in the same repo (REWORK.0).
const statePathPrefix = ".aiarch/state"

// projectFile is the whole-aggregate JSON document (one file = one aggregate = one
// consistency unit, the git analog of one Postgres row).
const projectFile = "project.json"

// appliedMutationsDir holds one committed dedup record per applied mutation
// (REWORK.3). Filenames are a filesystem-safe encoding of the idempotency key.
const appliedMutationsDir = "applied_mutations"

// RepoLocator resolves a project to its per-project git repo URL + CAS target
// branch. The deterministic per-project repo NAME is implicit to the store (REWORK.5
// / review Q2: "a well-known deterministic repo name"); the LOCATOR is the seam where
// C-PA-R wiring (composition root) supplies the concrete URL scheme —
// github.com/<owner>/<repo>.git in cloud, a file:// path in LOCAL. It is a function,
// not an RA call: no sideways edge.
//
// There is no cross-project registry index repo. The project catalog is DISCOVERED
// by enumerating the account's project repos (cloud: the GitHub App installation's
// repos filtered to the aiarch-project topic; local: the on-disk repos under the
// base dir). The enumeration capability is threaded in via ProjectCatalog, NOT a
// RegistryRepo() handle.
type RepoLocator interface {
	// ProjectRepo returns the git store handle for the given project's per-project
	// repo (the deterministic repo the App provisioned for projectID).
	ProjectRepo(projectID ProjectID) (*fwgithub.GitStore, error)
}

// BranchRepoLocator is an OPTIONAL capability a RepoLocator MAY implement to resolve a
// store handle bound to a CALLER-SUPPLIED branch (I-DESIGN-DISPATCH §2a). The GitStore
// uses it only when a non-empty branch override is threaded; a locator that does NOT
// implement it (or an empty branch) resolves the default-branch handle via ProjectRepo
// — so the branch-aware path is purely additive and the default path is unchanged.
type BranchRepoLocator interface {
	// ProjectRepoOnBranch returns the git store handle for projectID bound to branch
	// (the CAS target ref). The branch is a provider-neutral name; the locator maps it
	// to a git ref INSIDE the seam.
	ProjectRepoOnBranch(projectID ProjectID, branch string) (*fwgithub.GitStore, error)
}

// repoDescriber is an OPTIONAL capability a RepoLocator MAY implement to expose a
// human-readable identifier (the resolved repo's clone URL / local path) for
// DIAGNOSTIC TEXT ONLY — the project-identity guard (guardProjectIdentity, run
// from applyMutationOnBranchFiles' STEP 0) names it in its refused-write error
// so a human reading the failure can find the
// physical repo, not just the logical projectID. This is not a git lexeme (no
// ref/sha/tree crosses the seam) — the URL/path is already known plumbing detail
// surfaced back at NewGitLocal*/NewGitHub* construction time.
type repoDescriber interface {
	DescribeRepo(projectID ProjectID) string
}

// repoDescription returns a best-effort human-readable identifier for projectID's
// resolved repo, for error text only. Falls back to the projectID itself (per
// name-as-identity, REWORK.5 — the repo is deterministically named after it) when
// the locator does not implement repoDescriber.
func (s *GitStore) repoDescription(projectID ProjectID) string {
	if d, ok := s.locator.(repoDescriber); ok {
		if desc := d.DescribeRepo(projectID); desc != "" {
			return desc
		}
	}
	return string(projectID)
}

// projectRepo resolves the per-project store handle for a read/write. A non-empty
// branch override + a BranchRepoLocator-capable locator yields a branch-bound handle;
// otherwise the locator's default-branch ProjectRepo handle is returned (the original
// behavior). This is the SINGLE seam the branch-aware read-back + AwaitingReview-stage
// flow through — every other verb passes "" and is unperturbed.
func (s *GitStore) projectRepo(projectID ProjectID, branch string) (*fwgithub.GitStore, error) {
	if branch != "" {
		if bl, ok := s.locator.(BranchRepoLocator); ok {
			return bl.ProjectRepoOnBranch(projectID, branch)
		}
	}
	return s.locator.ProjectRepo(projectID)
}

// ProjectCatalogRef is one discovered project repo the catalog enumeration yields.
// It carries the logical project id (name-as-identity: the repo name IS the project
// id) and the display title (from the repo description set at adopt), so
// ListProjects can build a ProjectSummary WITHOUT a per-repo read for the title. The
// phase/progress still come from project.json (the N+1 read below).

// ProjectCatalog is the discover-by-enumeration seam ListProjects consumes in place
// of the deleted registry index. The composition root supplies the concrete
// enumeration (cloud: a sourceControlAccess.ListProjectRepos call mapped to refs;
// local: an on-disk scan of "aiarch-*" repos). It is a function-backed port, NOT a
// sibling RA the store calls directly — the no-sideways-edge discipline is preserved
// exactly as the cred is threaded in by the Manager's composition root. ENUMERATION
// IS THE CATALOG: there is no derived index to keep in sync.
type ProjectCatalog interface {
	// ListProjectRepos returns the project-repo refs for owner. The cred is threaded
	// for parity with the cloud token model; the local path ignores it.
	ListProjectRepos(ctx context.Context, owner OwnerScope, cred RepoCredential) ([]ProjectCatalogRef, error)
}

// GitStore is the concrete git-JSON + ref-CAS store the projectStateGitAdapter wraps
// to serve the generated ProjectStateAccess contract. It holds only the repo locator +
// a flag for whether the substrate is local on-disk git (LOCAL profile). Every call
// clones fresh through the satellite (stateless → safe under concurrency + Temporal
// replay). NO IO at construction.
type GitStore struct {
	locator RepoLocator
	// catalog is the discover-by-enumeration seam ListProjects uses (replaces the
	// deleted registry index). nil is permitted; ListProjects then returns an empty
	// catalog (a store wired for the write/read verbs but not the landing grid).
	catalog ProjectCatalog
	// local marks the LOCAL on-disk-git profile: the credential is a trivially-valid
	// local credential and the git transport attaches no HTTP auth. In cloud this is
	// false and a non-zero RepoCredential is required.
	local bool
	// clock server-resolves ActivityGitStatus.UpdatedAt (D-PA-GIT, GIT.1: the
	// timestamp is server-resolved at commit, never caller-minted). Defaults to
	// time.Now; injectable for deterministic tests.
	clock func() time.Time
}

// now returns the server-resolved current time (the injected clock, or time.Now).
func (s *GitStore) now() time.Time {
	if s.clock != nil {
		return s.clock().UTC()
	}
	return time.Now().UTC()
}

// NewGitStore builds the git-JSON store over a repo locator. `local` selects the
// LOCAL on-disk-git profile (no HTTP credential). The catalog (discover-by-
// enumeration seam for ListProjects) is wired separately via WithCatalog so the
// existing call sites (write/read verbs) keep compiling; a store with no catalog
// returns an empty landing grid. No IO.
func NewGitStore(locator RepoLocator, local bool) (*GitStore, error) {
	if locator == nil {
		return nil, fwra.New(fwra.ContractMisuse, "projectstate.NewGitStore: nil locator")
	}
	return &GitStore{locator: locator, local: local}, nil
}

// WithCatalog returns a copy of the store wired with the discover-by-enumeration
// catalog seam ListProjects consumes (the composition root supplies the concrete
// cloud/local enumeration). Kept separate from NewGitStore so the locator-only call
// sites are unaffected.
func (s *GitStore) WithCatalog(catalog ProjectCatalog) *GitStore {
	cp := *s
	cp.catalog = catalog
	return &cp
}

// WithClock returns a copy of the store using the supplied clock to server-resolve
// ActivityGitStatus.UpdatedAt (D-PA-GIT). For deterministic tests; production wiring
// leaves the default time.Now.
func (s *GitStore) WithClock(clock func() time.Time) *GitStore {
	cp := *s
	cp.clock = clock
	return &cp
}

// gitAuth folds the provider-neutral RepoCredential into the satellite's GitAuth.
// In LOCAL it is a no-op local credential; in cloud the credential Bytes become
// the bearer token. A zero credential against a cloud remote is a caller
// pre-condition violation.
func (s *GitStore) gitAuth(cred RepoCredential, op string) (fwgithub.GitAuth, error) {
	if s.local {
		return fwgithub.GitAuth{Local: true}, nil
	}
	if cred.IsZero() {
		return fwgithub.GitAuth{}, fwra.New(fwra.ContractMisuse, "projectstate."+op+": empty RepoCredential (cloud profile requires a minted credential)")
	}
	return fwgithub.GitAuth{Token: string(cred.Bytes)}, nil
}

// ---------------------------------------------------------------------------
// Atomic business verbs — each loads the project subtree, runs the dedup-first /
// version-guard / pure-transition discipline, and CAS-pushes the new state +
// dedup record in ONE commit (REWORK.3 same-commit coupling).
// ---------------------------------------------------------------------------

// StageArtifactForReviewOnBranch is the branch-aware AwaitingReview thin-write the
// design Managers use during the AwaitingReview window (I-DESIGN-DISPATCH §2a). The
// staged-slot status flip rides over the SESSION BRANCH the draft lives on so the
// review state sits with the draft (the settled "stage/commit-branch" nuance). An
// EMPTY branch behaves EXACTLY as StageArtifactForReview (the default/main) — zero
// perturbation to every existing caller.
func (s *GitStore) StageArtifactForReviewOnBranch(ctx context.Context, projectID ProjectID, expectedVersion Version, branch string, model ArtifactModel, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	return s.stageArtifactForReviewOnBranch(ctx, projectID, expectedVersion, branch, model, cred, idempotencyKey)
}

func (s *GitStore) stageArtifactForReviewOnBranch(ctx context.Context, projectID ProjectID, expectedVersion Version, branch string, model ArtifactModel, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if model == nil {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate.StageArtifactForReview: nil staged model")
	}
	kind := model.Kind()
	return s.applyMutationOnBranch(ctx, "StageArtifactForReview", projectID, expectedVersion, slotFootprint(kind), branch, cred, idempotencyKey, modeUpsert, func(p *Project) error {
		slot, ok := slotPtr(p, kind)
		if !ok {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf("projectstate.StageArtifactForReview: unknown kind %s", kind))
		}
		slot.Status = ReviewAwaitingReview
		slot.Model = model
		slot.Notes = ""
		// A fresh stage supersedes any prior-round critique read-back on this slot.
		slot.CritiqueVerdict = ""
		slot.CritiqueNotes = ""
		// DURABLE REVIEW LEDGER (review-ledger §3): the ReviewThread is NOT cleared on a
		// (re)stage — unlike the critique carrier it accumulates across redraft rounds. On a
		// redraft the drafting agent commits per-comment responses (+ a proposed status) into
		// the thread on this branch; reconcile every non-waived entry's effective status from
		// its response so the reviewer sees the truth the server decides, not the status the
		// agent proposed. A no-op on the first stage (empty thread).
		slot.ReviewThread = normalizeReviewThread(slot.ReviewThread)
		return nil
	})
}

// ReconcileBranchFromMain resolves a diverged activity branch server-side (F80c): it
// reads main's committed aggregate and overlays every slot the branch is NOT drafting onto
// the branch tip, then commits that reconciliation to the branch. project.json is a
// SERVER-OWNED, SINGLE-WRITER-PER-SLOT document, so the branch legitimately owns only the
// slots in `kinds`; adopting main's other slots makes the branch's project.json differ from
// main only there, so the PR's 3-way merge (over the multi-line document) no longer conflicts
// and the approve-time merge can complete. It is the branch-write twin of the workflow's
// aiarch-state-mcp reconcile (both call the same overlay semantics). An EMPTY branch is a
// no-op error (reconciliation only makes sense against a real session branch).
//
// PRESERVE A SET, NOT A SLOT (stage 4b2 Task 6; F80c's real case). The overlay adopts main's
// copy of every slot EXCEPT the ones this branch is actively drafting. That used to be
// exactly one, because a co-author session owned one artifact kind; the generic child's
// `requirements` walk owns FOUR on one branch, and preserving one of four means silently
// replacing three live drafts with main's older copies at the moment a diverged PR is being
// repaired — the worst possible moment for a quiet data loss. An EMPTY/nil `kinds` preserves
// nothing and adopts main's every slot, which is exactly the construction case: a
// construction branch drafts no artifact slot at all.
func (s *GitStore) ReconcileBranchFromMain(ctx context.Context, projectID ProjectID, expectedVersion Version, branch string, kinds []ArtifactKind, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if branch == "" {
		// The op name is the CONTRACT op's (reconcileBranchFromMain) — it names the verb a
		// reader finds in the service contract and in the reconcile commit message, and it
		// stays put across Task 7's rename so no dedup record or commit subject churns twice.
		return 0, fwra.New(fwra.ContractMisuse, "projectstate.ReconcileBranchFromMain: empty branch (nothing to reconcile)")
	}
	// Read main's committed aggregate — the source of every OVERLAID slot's latest content.
	mainProj, err := s.readProjectOnBranch(ctx, projectID, "", cred)
	if err != nil {
		return 0, err
	}
	preserve := make(map[ArtifactKind]bool, len(kinds))
	for _, k := range kinds {
		preserve[k] = true
	}
	return s.applyMutationOnBranch(ctx, "ReconcileBranchFromMain", projectID, expectedVersion, nil, branch, cred, idempotencyKey, modeUpsert, func(p *Project) error {
		// p is the session-branch tip; overlay main's slots for every kind this branch is NOT
		// drafting, leaving every in-flight draft (+ its review ledger) intact.
		for _, e := range slotTable() {
			if preserve[e.kind] {
				continue
			}
			*e.ptr(p) = *e.ptr(&mainProj)
		}
		return nil
	})
}

// CommitArtifactWithProvenance is the provenance-recording Commit (PM-P2-4): the SAME atomic
// commit-on-main as CommitArtifact, plus it stamps a Provenance record onto the committed
// slot — committedAt server-resolved from the store clock (RA code, time.Now() is fine),
// approvedBy/draftedBy threaded from the manager's approve→commit path.
func (s *GitStore) CommitArtifactWithProvenance(ctx context.Context, projectID ProjectID, expectedVersion Version, kind ArtifactKind, approvedBy, draftedBy string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	prov := &Provenance{
		CommittedAt: s.now().UTC().Format(time.RFC3339),
		ApprovedBy:  approvedBy,
		DraftedBy:   draftedBy,
	}
	return s.applyMutation(ctx, "CommitArtifact", projectID, expectedVersion, slotFootprint(kind), cred, idempotencyKey, modeUpsert, commitTransition(kind, prov))
}

// ---------------------------------------------------------------------------
// Review-ledger verbs (review-ledger feature, founder-ratified 2026-07-05).
// The durable comment ledger lives on the ArtifactSlot; these verbs mutate it on the
// session branch during the AwaitingReview window (same substrate routing as Reject),
// with the branch=="" main-path fallback every existing verb preserves.
// ---------------------------------------------------------------------------

// SeedReviewCommentsOnBranch appends OPEN ledger comments to a slot's ReviewThread WITHOUT
// any status change (F38 amendments). At an amendment session's start the reopening feedback
// is seeded here as round-0 open entries — the "why" the drafting agent must address and the
// reviewer tracks — on the SAME session branch the draft was staged on. It reuses the same
// deterministic, idempotent append as the reject path (ApplyReviewBatch).
//
// replies carries the QUEUED-REPLIES half of the same feedback (design §3.7), for the callers
// that recover a memory-only reject: the reviewer's "still vague" belongs in the thread it was
// written against, and a seed that could only mint fresh comments would re-file it as a new,
// unanchored one — the very detachment replyTo exists to prevent.
func (s *GitStore) SeedReviewCommentsOnBranch(ctx context.Context, projectID ProjectID, expectedVersion Version, branch string, kind ArtifactKind, round int64, comments []ReviewComment, replies []ReviewReply, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	return s.applyMutationOnBranch(ctx, "SeedReviewComments", projectID, expectedVersion, slotFootprint(kind), branch, cred, idempotencyKey, modeUpsert, func(p *Project) error {
		slot, ok := slotPtr(p, kind)
		if !ok {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf("projectstate.SeedReviewComments: unknown kind %s", kind))
		}
		if slot.Status == ReviewNone || slot.Model == nil {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf("projectstate.SeedReviewComments: slot %s is unpopulated (stage a model first)", kind))
		}
		updated, err := ApplyReviewBatch(slot.ReviewThread, round, comments, replies)
		if err != nil {
			return err
		}
		slot.ReviewThread = updated
		return nil
	})
}

// AcknowledgeStaleBasis clears a committed slot's StaleBasis flag and records the reviewer's
// "reviewed — unaffected" decision as a durable staleAck audit entry, in one atomic commit on
// main (F45). It is the non-redraft counterpart to reconcile-via-amendment: a basis change
// that does NOT affect the artifact would otherwise produce a byte-identical redraft that
// dies at the no-change gate, so this lets the reviewer clear the flag with an audit trail
// instead. Idempotent: a slot that is already un-stale (a repeat ack, or a concurrent
// reconcile) is a no-op success — no second audit entry. Errors: unknown kind or an
// uncommitted slot → ContractMisuse.
func (s *GitStore) AcknowledgeStaleBasis(ctx context.Context, projectID ProjectID, expectedVersion Version, kind ArtifactKind, note string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	return s.applyMutationOnBranch(ctx, "AcknowledgeStaleBasis", projectID, expectedVersion, slotFootprint(kind), "", cred, idempotencyKey, modeRequireExisting,
		acknowledgeStaleBasisTransition(kind, note))
}

// acknowledgeStaleBasisTransition is the pure slot half of AcknowledgeStaleBasis,
// named so the activity-scoped form on activityExecutionAccess can run the SAME
// transition after its own row guard. Two copies of this rule is how the two verbs
// would come to disagree about what acknowledging means.
func acknowledgeStaleBasisTransition(kind ArtifactKind, note string) func(p *Project) error {
	return func(p *Project) error {
		slot, ok := slotPtr(p, kind)
		if !ok {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf("projectstate.AcknowledgeStaleBasis: unknown kind %s", kind))
		}
		if slot.Status != ReviewCommitted {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf("projectstate.AcknowledgeStaleBasis: slot %s is not committed (only a committed, stale artifact can be acknowledged)", kind))
		}
		if !slot.StaleBasis {
			// Already un-stale (repeat ack / raced reconcile): a no-op success, no duplicate audit entry.
			return nil
		}
		slot.StaleBasis = false
		slot.ReviewThread = appendStaleAck(slot.ReviewThread, staleAckAuthorRole, note)
		return nil
	}
}

// staleAckAuthorRole is the reviewer role stamped on a staleAck audit entry. At the design
// review gate the reviewer who acknowledges staleness is the architect.
const staleAckAuthorRole = "architect"

// SetOperatingModel records the project-level WHO-OPERATES choice (founder ruling
// 2026-07-05). Like SetResearchInput it is a Method-INPUT head-state write, NOT a
// co-authored artifact: modeRequireExisting (the project must already exist), an
// idempotent CAS mutation, no slot transition. The value MUST be one of the two known
// models (Valid) — an unknown wire value is a terminal ContractMisuse, never persisted.
func (s *GitStore) SetOperatingModel(ctx context.Context, projectID ProjectID, expectedVersion Version, model OperatingModel, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if !model.Valid() {
		return 0, fwra.New(fwra.ContractMisuse, fmt.Sprintf("projectstate.SetOperatingModel: unknown operating model %q", string(model)))
	}
	return s.applyMutation(ctx, "SetOperatingModel", projectID, expectedVersion, fp(operatingModelFootprint), cred, idempotencyKey, modeRequireExisting, func(p *Project) error {
		p.OperatingModel = model
		return nil
	})
}

// AdvancePhase moves the project to the next Method phase (system design →
// project design → construction) in one atomic version-guarded commit.
//
// THE CEILING IS PART OF THE VERB, and its absence was the root defect behind the
// M0 double-writer race. Phase is a THREE-member closed enum (PhaseSystemDesign 0,
// PhaseProjectDesign 1, PhaseConstruction 2) and this body was a bare `p.Phase++`,
// so a second caller arriving after the phase was already sealed pushed Phase to
// the unnamed ordinal 3 — and BOTH construction dispatchers (nextEligibleActivity
// and PumpSweepWorkflow) select on `Phase == PhaseConstruction` exactly, so the
// project went permanently quiet with nothing written anywhere to say why. Two
// writers reach this verb on an M0 approve (the child's own seal and the
// deliveryManager façade the SPA calls), so a ceiling on the WRITE is the only
// place the invariant holds no matter which of them wins the race.
//
// The refusal is ContractMisuse (terminal, non-retryable): asking for a phase
// beyond the last member is not a conflict a retry can heal, and the Manager's
// seal-side conflict loop must not spin on it.
func (s *GitStore) AdvancePhase(ctx context.Context, projectID ProjectID, expectedVersion Version, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	return s.applyMutation(ctx, "AdvancePhase", projectID, expectedVersion, fp(advancePhaseFootprint), cred, idempotencyKey, modeUpsert, func(p *Project) error {
		if p.Phase >= lastPhase {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf(
				"projectstate.AdvancePhase: project %s is already at the last Method phase (%d); there is no phase beyond construction",
				projectID, int(p.Phase)))
		}
		p.Phase++
		return nil
	})
}

// lastPhase is the highest NAMED member of the Phase enum — the ceiling AdvancePhase
// refuses to cross. It is spelled as the named constant rather than a literal so that
// adding a phase (Operations is the documented next one) moves the ceiling with it.
const lastPhase = PhaseConstruction

// SetResearchInput takes the wire {Title, Content} corpus (unchanged) but persists it as
// FILES (F42, founder ruling 2026-07-05): each source's Content is written to
// .aiarch/state/research/<NN>-<slug>.txt and project.json stores only the {Title, Path,
// ContentBytes} pointer (content structurally absent). The corpus files and the project.json
// pointer land in ONE atomic commit sharing the same idempotency ledger — no CommitManagedFiles
// allowlist, no platform change. A re-run with the same key dedups to the prior version.
func (s *GitStore) SetResearchInput(ctx context.Context, projectID ProjectID, expectedVersion Version, research ResearchInput, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if research.IsZero() {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate.SetResearchInput: empty research (no sources)")
	}
	// Compute the corpus files (keyed RELATIVE to statePathPrefix) + the persisted pointers
	// deterministically from the input, up-front. Both ride the same atomic commit.
	files := map[string][]byte{}
	corpus := ResearchCorpus{Sources: make([]ResearchSourceRef, len(research.Sources))}
	for i, src := range research.Sources {
		files[researchFileRel(i, src.Title)] = []byte(src.Content)
		corpus.Sources[i] = ResearchSourceRef{
			Title:        src.Title,
			Path:         researchPath(i, src.Title),
			ContentBytes: int64(len(src.Content)),
		}
	}
	return s.applyMutationOnBranchFiles(ctx, "SetResearchInput", projectID, expectedVersion, fp(researchFootprint), "", cred, idempotencyKey, modeRequireExisting, files, func(p *Project) error {
		// Replace the whole corpus pointer set. Stale corpus files from a prior
		// SetResearchInput at other indices/slugs are dropped implicitly: buildStateFiles
		// carries forward research/* from the snapshot, but the pointer set is authoritative
		// for what the drafting Action reads, and a fresh full set supersedes the old.
		p.Research = corpus
		return nil
	})
}

// CreateProject seeds the project repo's project.json at Version 1, OR RESUMES an
// existing project. There is NO SECOND WRITE: the founder-ruled
// discover-by-enumeration model (2026-06-14) made the per-project repo itself the
// catalog entry — the repo's existence + its aiarch-project topic + its description
// (the title) ARE the catalog row that ListProjects enumerates. The repo is ADOPTED
// (with topic + description) by the projectManager's
// sourceControlAccess.AdoptProjectRepo BEFORE this call. CreateProject persists the
// supplied projectID VERBATIM as the project.json `id` — it never re-encodes it with
// an "aiarch-" prefix.
//
// PERMISSIVE-RESUME (founder ruling 2026-06-16): adopt is no longer strict-empty, so a
// repo handed to CreateProject MAY already carry a committed `.aiarch/state/project.json`
// from a prior run (the agentic Action's commits, or an earlier create). In that case
// this verb RE-INITIALIZES the project FROM CURRENT PROGRESS — it READS the existing
// committed state and returns its Version (an idempotent RESUME), NOT an already-exists
// error and NOT a clobber/reset. A repo with no committed project.json → fresh init at
// Version 1 (the original behavior). The read is the SAME branch-tip read the write path
// uses (the observed CAS base), so the resume reflects the latest committed progress.
func (s *GitStore) CreateProject(ctx context.Context, projectID ProjectID, owner OwnerScope, name string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if owner == "" {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate.CreateProject: empty owner")
	}
	if projectID == "" {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate.CreateProject: zero projectID")
	}

	// RESUME probe: if the repo already carries a committed project.json, re-initialize
	// the project FROM CURRENT PROGRESS — return its existing Version without writing.
	// This is the permissive-resume path: it preserves the existing state (no clobber)
	// and is idempotent (a re-run against an already-created repo returns the same
	// project). A genuine NotFound (no state yet) falls through to the fresh init below.
	//
	// This does NOT delegate to s.ReadProject: that helper (via decodeProjectFromSnapshot)
	// STAMPS the requested projectID onto whatever it decodes and never compares it to the
	// on-disk `id` — so a bare ReadProject-based resume probe would report a FABRICATED
	// SUCCESS (existing.Version, nil) for a foreign projectID against an already-occupied
	// repo, without ever reaching applyMutationOnBranchFiles' STEP 0 identity guard
	// (guardProjectIdentity).
	// That is worse than the byte-corruption the guard elsewhere prevents: no bytes are
	// written, but the caller walks away believing a project was created that never was.
	// Read the raw snapshot ourselves instead and run the SAME guardProjectIdentity check
	// the write path uses, before any decode.
	auth, err := s.gitAuth(cred, "CreateProject")
	if err != nil {
		return 0, err
	}
	repo, err := s.projectRepo(projectID, "")
	if err != nil {
		return 0, err
	}
	snap, err := repo.ReadSubtree(ctx, statePathPrefix, auth)
	if err != nil {
		return 0, err
	}
	if err := guardProjectIdentity(snap, "CreateProject", projectID, s.repoDescription(projectID)); err != nil {
		return 0, err
	}
	existing, exists, err := decodeProjectFromSnapshot(snap, projectID)
	if err != nil {
		// A real decode fault (malformed committed JSON/slots) is surfaced; classification
		// is already fwra.ContractMisuse from decodeProjectDoc.
		return 0, err
	}
	if exists {
		// State already committed (and, per the guard above, committed to THIS projectID)
		// — RESUME (return the existing version, no write).
		return existing.Version, nil
	}

	// Fresh init: no committed state — seed project.json at Version 1.
	return s.applyMutation(ctx, "CreateProject", projectID, 0, nil, cred, idempotencyKey, modeCreateOnly, func(p *Project) error {
		p.Owner = owner
		p.Name = name
		p.Phase = PhaseSystemDesign
		// A fresh project is born EXPLICITLY self-operated (founder ruling 2026-07-05),
		// the back-compat operating model — the customer runs the built app in their own
		// infra. The UI/MCP may flip it to archistrator-operated before StartSystemDesign
		// via SetOperatingModel. Only pre-field legacy project.json documents are ever
		// empty; those read as self-operated via OperatingModel.OrDefault.
		p.OperatingModel = OperatingModelSelfOperated
		// A fresh project is born on the LEGACY/EXPLICIT review policy — Preset stays
		// nil until a human chooses a dial value through SetReviewPolicy.
		//
		// It USED to be born "vibes" (Task 7, 2026-07-19), on the rationale that an
		// empty GatedPhasesByType already gated nothing (RequiresHuman's zero-value
		// "pure vibes"), so an explicit default "changes no dispatch decision". That
		// rationale held for exactly one day. The design vibes autogate (2026-07-20)
		// made the PRESET ITSELF mean "auto-approve every design artifact":
		// coauthorartifact.go / coauthorphase2artifact.go set policyAutoApprove from
		// Preset DIRECTLY, not through the policy gate method (what today's reviewEngine
		// decides via ProposeReviews's RequiresHuman verdict — see its own MOVED note
		// below). From then on, seeding the preset at BIRTH silently removed the human
		// design gate from every project ever created — a co-author session
		// auto-approved its own draft and committed it
		// with approvedBy "policy:vibes", so the architect's approval, which is the
		// Method's commit authority, was never asked for.
		//
		// Nil is behavior-IDENTICAL to vibes for CONSTRUCTION (the reviewEngine's
		// legacy-preset arm looks the phase up in an empty map — ungated, with the
		// non-overridable deploy/spend/schema floor unchanged), and it restores the
		// DESIGN gate, which that same engine now decides for both rails. The
		// local-first funnel's "vibes by default" is scoped to LOCAL mode (the plan's
		// Task 7 is titled "Review-policy floor for local mode"), so it belongs to
		// `archistrator init`'s scaffold — not to this one code path, which first
		// materializes project.json for EVERY project, local or hosted.
		return nil
	})
}

// ReadProject returns the whole head-state aggregate from the project repo's
// project.json. fwra.NotFound when the aggregate has not been created. It reads the
// locator's DEFAULT branch (main) — the canonical committed head.
func (s *GitStore) ReadProject(rc fwra.Context, projectID ProjectID, cred RepoCredential) (Project, error) {
	return s.readProjectOnBranch(rc.Context, projectID, "", cred)
}

// ReadProjectOnBranch is the branch-aware read-back the design Managers use during
// the AwaitingReview window (I-DESIGN-DISPATCH §2a): an OPTIONAL per-read branch
// override resolves a per-branch GitStore handle so the read reflects the
// not-yet-merged draft the Action committed on the session branch. An EMPTY branch
// behaves EXACTLY as ReadProject (the locator's default/main) — zero perturbation to
// every existing caller. The branch override is a Manager-threaded provider-NEUTRAL
// name; the locator maps it to a git ref INSIDE the seam.
func (s *GitStore) ReadProjectOnBranch(ctx context.Context, projectID ProjectID, branch string, cred RepoCredential) (Project, error) {
	return s.readProjectOnBranch(ctx, projectID, branch, cred)
}

func (s *GitStore) readProjectOnBranch(ctx context.Context, projectID ProjectID, branch string, cred RepoCredential) (Project, error) {
	if projectID == "" {
		return Project{}, fwra.New(fwra.ContractMisuse, "projectstate.ReadProject: zero projectID")
	}
	auth, err := s.gitAuth(cred, "ReadProject")
	if err != nil {
		return Project{}, err
	}
	repo, err := s.projectRepo(projectID, branch)
	if err != nil {
		return Project{}, err
	}
	snap, err := repo.ReadSubtree(ctx, statePathPrefix, auth)
	if err != nil {
		return Project{}, err
	}
	p, exists, err := decodeProjectFromSnapshot(snap, projectID)
	if err != nil {
		return Project{}, err
	}
	if !exists {
		return Project{}, fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.ReadProject: no state for project %s", projectID))
	}
	return p, nil
}

// ListProjects builds the landing-grid catalog by ENUMERATING owner's project repos
// (founder ruling 2026-06-14 — the registry index is removed). It is an N+1 read: ONE
// enumeration (the ProjectCatalog seam: cloud lists the GitHub App installation's
// aiarch-project repos; local scans the on-disk base dir) PLUS one project.json read
// per discovered project to recover phase + slot progress. The title comes from the
// repo description carried on the catalog ref (no extra read for it). This is
// ACCEPTABLE at current scale; the optimization path if it ever matters is to carry
// phase/progress in the repo topic/description so the per-repo read can be dropped.
//
// An owner with no project repos (or a store with no catalog wired) yields an empty
// slice. A project repo whose project.json cannot yet be read (provisioned but
// CreateProject not yet committed) is included with the catalog title + zero progress
// rather than dropped — the repo's existence already means the project exists. A
// project whose state cannot be read for any other reason (an auth or transient
// fault, or malformed committed state) is SKIPPED with a warning that names it: one
// unreadable project must not fail the owner's whole list (fix-F review ruling).
//
// A CREDENTIAL fault is not one project's fault, and fails the whole list (fix-G
// review ruling): the listing reads every project with the one credential, so a
// credential that cannot be used, or that every project refuses, would otherwise
// blank the grid with nothing but warnings to say why. So:
//   - a credential that cannot authenticate anything (gitAuth refuses it) fails
//     the call before any project is read;
//   - an auth refusal on EVERY project read fails the call with an Auth error;
//   - an auth refusal on SOME projects, beside projects the same credential read,
//     is those projects' fault (e.g. a repo outside the installation's grant): each
//     is skipped with a warning, like any other per-project read fault.
func (s *GitStore) ListProjects(ctx context.Context, owner OwnerScope, cred RepoCredential) ([]ProjectSummary, error) {
	if owner == "" {
		return nil, fwra.New(fwra.ContractMisuse, "projectstate.ListProjects: empty owner")
	}
	if s.catalog == nil {
		return []ProjectSummary{}, nil
	}
	if _, err := s.gitAuth(cred, "ListProjects"); err != nil {
		return nil, err
	}
	refs, err := s.catalog.ListProjectRepos(ctx, owner, cred)
	if err != nil {
		return nil, err
	}
	out := make([]ProjectSummary, 0, len(refs))
	// Every project read attempted, and those the credential was refused for: when
	// the two are equal the credential, not a project, is at fault.
	attempted, refused := 0, 0
	var refusal error
	for _, ref := range refs {
		if ref.ProjectID == "" {
			// A repo whose name carried no parseable project id is skipped, and says so
			// (fix-E review): a project must never vanish from the catalog silently.
			slog.WarnContext(ctx, "projectstate.ListProjects: skipping a catalog repo with no project id",
				"owner", string(owner), "title", ref.Title)
			continue
		}
		// N+1: read the per-project head-state for phase + progress + (fallback) title.
		attempted++
		summary, perr := s.listedSummary(ctx, owner, ref, cred)
		if perr != nil {
			// A real read fault on one project (auth/transient/infra, or malformed
			// committed state) SKIPS that project, and says so: it must not fail the
			// owner's whole list and blank the landing grid (fix-F review ruling). The
			// log names WHICH project, since the fault itself may not (fix-E review).
			// An auth refusal is counted too: refused for EVERY project, it is the
			// credential's fault, and the call fails below.
			if isAuth(perr) {
				refused++
				refusal = perr
			}
			slog.WarnContext(ctx, "projectstate.ListProjects: skipping a project that could not be read",
				"projectID", ref.ProjectID.String(), "reason", perr.Error())
			continue
		}
		out = append(out, summary)
	}
	if attempted > 0 && refused == attempted {
		return nil, fwra.Wrap(fwra.Auth, refusal, fmt.Sprintf(
			"projectstate.ListProjects: the credential was refused for all %d of owner %s's projects", attempted, owner))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ProjectID.String() > out[j].ProjectID.String()
	})
	return out, nil
}

// listedSummary is one catalog project's ListProjects row: the catalog's title,
// filled from the project's head-state when that can be read. A NotFound head-state
// (repo provisioned, project.json not yet committed) is tolerated: the row stands on
// the repo's existence + title, with no progress. Any other read fault is returned,
// for ListProjects to skip the project on (or, refused for every project, to fail).
func (s *GitStore) listedSummary(ctx context.Context, owner OwnerScope, ref ProjectCatalogRef, cred RepoCredential) (ProjectSummary, error) {
	summary := ProjectSummary{
		ProjectID:  ref.ProjectID,
		Name:       ref.Title,
		Owner:      owner,
		Phase:      PhaseSystemDesign,
		TotalCount: len(Phase1RequiredKinds()),
	}
	p, docUpdatedAt, err := s.readProjectForList(ctx, ref.ProjectID, cred)
	if isNotFound(err) {
		// Said, not silent (fix-E review), at Debug: it is an expected state, and the
		// landing grid re-lists on every visit, so at Info the same line repeated on
		// every read (fix-F review).
		slog.DebugContext(ctx, "projectstate.ListProjects: listing a project without its head-state",
			"projectID", ref.ProjectID.String(), "reason", err.Error())
		return summary, nil
	}
	if err != nil {
		return ProjectSummary{}, err
	}
	applyHeadState(&summary, p, docUpdatedAt)
	return summary, nil
}

// applyHeadState fills a catalog row from the project's head-state: its phase and
// progress, its stored owner, and the flags the landing grid shows.
func applyHeadState(summary *ProjectSummary, p Project, docUpdatedAt time.Time) {
	if summary.Name == "" {
		summary.Name = p.Name
	}
	// Report the project's CANONICAL STORED owner, not the caller's requested
	// owner scope (the enumeration key). The two normally coincide, but a caller
	// may pass a wildcard/placeholder scope (e.g. "{}") and must still see each
	// project's real owner — the same value get-project returns. Fall back to the
	// enumeration scope only when the head-state carries no owner yet.
	if p.Owner != "" {
		summary.Owner = p.Owner
	}
	summary.Phase = p.Phase
	// projectUpdatedAt checks ActivityGit entries; docUpdatedAt is the
	// doc-level stamp written on every mutation (the fallback for construction-
	// phase projects that have committed design slots but no git activity yet).
	summary.UpdatedAt = projectUpdatedAt(p)
	if summary.UpdatedAt.IsZero() {
		summary.UpdatedAt = docUpdatedAt
	}
	summary.CommittedCount, summary.TotalCount = phaseProgress(p)
	// OperatorPaused (fix round 1, Task 7c): surfaces the SAME head-state flag
	// PumpSweepWorkflow's eligibility filter reads, at zero extra I/O cost — p
	// is already the full per-project read this N+1 pass performs. Omitted
	// (nil) rather than always-set-false, mirroring the doc field's own
	// "omitted when false" convention (Project.OperatorPaused).
	if p.OperatorPaused {
		paused := true
		summary.OperatorPaused = &paused
	}
	// ConstructionComplete (Task 13, finish-construction): surfaces the SAME
	// derived construction-complete signal on the catalog row, at zero extra
	// I/O cost — p is already the full per-project read this N+1 pass performs.
	// Omitted (nil) unless true, mirroring the OperatorPaused convention above.
	if isConstructionComplete(p) {
		complete := true
		summary.ConstructionComplete = &complete
	}
}

// isConstructionComplete derives the catalog's construction-complete signal
// (Task 13, finish-construction; list-driven since Task 7a): true iff the project
// has entered Construction (Phase == PhaseConstruction), has a COMMITTED Phase-2
// activity list with at least one activity, and EVERY listed activity has a
// construction row whose EFFECTIVE state (EffectiveConstructionPhase — stored where
// the pump wrote it, the attempt ledger where it did not) is BOTH
// ActivityConstructionDone AND BuildIntegrated.
//
// The committed list, not the rows, is the domain. Iterating the rows made "every
// row is done" read as "construction is done" while activities that were never
// started have no row at all — 23 ledger-Done rows beside 6 rowless activities would
// have flipped this true the moment the ledger was read — and let a stale row naming
// an activity the plan no longer holds veto completion. A listed activity with no row
// has not started. A row that is merely Done-but-not-integrated (the Skipped/TakenOver
// shape RecordActivityExited leaves) or still Running/Failed keeps the project
// incomplete: Phase alone is not sufficient. The webApp TS side
// (contracts/operating.ts deriveOperating) applies the same list-driven rule over the
// view-model's already-resolved rows. Unexported: only ListProjects (same
// package) calls it today.
//
// THE PHASE CLAUSE IS NOW THE ONLY GUARD, and that is worth saying out loud. "has a
// COMMITTED Phase-2 activity list with at least one activity" was independent evidence
// that the Phase-2 seal had passed; since 2026-10-02 project BIRTH commits a THREE-activity
// design-prefix list (delivery.seedDesignPrefixPlan), so a committed non-empty list proves
// nothing about the seal any more. Phase == PhaseConstruction still carries it — nothing
// reaches that phase without phase2SealGate — but the redundancy that used to back it up
// is gone, so do not relax the phase clause on the strength of the list clause.
func isConstructionComplete(p Project) bool {
	if p.Phase != PhaseConstruction || p.ActivityList.Status != ReviewCommitted {
		return false
	}
	list, ok := p.ActivityList.Model.(*ActivityList)
	if !ok || list == nil || len(list.Activities) == 0 {
		return false
	}
	for _, item := range list.Activities {
		row, exists := p.ActivityExecution[item.Name]
		if !exists {
			return false
		}
		state, build := EffectiveConstructionPhase(row, item)
		if state != ActivityConstructionDone || build != BuildIntegrated {
			return false
		}
	}
	return true
}

// readProjectForList reads the project head-state for the ListProjects N+1 pass.
// It returns the decoded Project and the best-available catalog timestamp, in
// priority order:
//  1. The doc-level UpdatedAt field (stamped by buildStateFiles on every write
//     after this field was added; zero for older project.json docs).
//  2. The git branch-tip commit time from the snapshot (the author timestamp of
//     the most recent commit to the state subtree — always available when the
//     repo has at least one commit).
//
// The zero time is returned only when neither source has data (e.g. a repo
// whose branch has no commits yet). The catalog's project-id tiebreak then
// orders the row. This private helper exists so ListProjects can carry the
// doc-level and commit-level timestamps without changing the public ReadProject
// signature or the Project aggregate type (which lives in a no-touch file).
func (s *GitStore) readProjectForList(ctx context.Context, projectID ProjectID, cred RepoCredential) (Project, time.Time, error) {
	if projectID == "" {
		return Project{}, time.Time{}, fwra.New(fwra.ContractMisuse, "projectstate.readProjectForList: zero projectID")
	}
	auth, err := s.gitAuth(cred, "ReadProject")
	if err != nil {
		return Project{}, time.Time{}, err
	}
	repo, err := s.projectRepo(projectID, "")
	if err != nil {
		return Project{}, time.Time{}, err
	}
	snap, err := repo.ReadSubtree(ctx, statePathPrefix, auth)
	if err != nil {
		return Project{}, time.Time{}, err
	}
	raw, ok := snap.Files[projectFile]
	if !ok {
		return Project{}, time.Time{}, fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.ReadProject: no state for project %s", projectID))
	}
	// Decode the doc-level UpdatedAt from the raw bytes (best-effort: zero when
	// the field is absent in older project.json documents).
	var docTime struct {
		UpdatedAt time.Time `json:"updatedAt"`
	}
	_ = json.Unmarshal(raw, &docTime)
	// Pick the best-available timestamp: doc-level stamp (most precise, written
	// on every mutation after the field was introduced) > git commit time
	// (always available for an existing repo, coarser-grained) > zero.
	ts := docTime.UpdatedAt
	if ts.IsZero() {
		ts = snap.CommitTime // zero when no commits yet; non-fatal
	}
	p, exists, err := decodeProjectDoc(raw, projectID)
	if err != nil {
		return Project{}, time.Time{}, err
	}
	if !exists {
		return Project{}, time.Time{}, fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.ReadProject: no state for project %s", projectID))
	}
	return p, ts, nil
}

// phaseProgress reports, for the project's current phase, how many of the
// required artifact slots are committed and the total required count.
//
//   - PhaseSystemDesign: Phase 1 required kinds only.
//   - PhaseProjectDesign: Phase 2 required kinds only (the Phase-1 baseline is
//     already fully committed to advance here; the SPA progress badge tracks
//     the CURRENT phase's work).
//   - PhaseConstruction: the full Phase-1 + Phase-2 design baseline (all 17
//     kinds), which must be entirely committed before construction begins. This
//     gives the catalog a meaningful 17/17 progress badge that reflects the
//     completed design work rather than returning 0/0 (the old default).
//   - Phases beyond construction: no defined required set; returns (0, 0).
//
// Mirrors the Postgres phaseSlotCounts over the in-memory aggregate (the git
// path already has the decoded Project).
func phaseProgress(p Project) (committed, total int) {
	var required []ArtifactKind
	switch p.Phase {
	case PhaseSystemDesign:
		required = Phase1RequiredKinds()
	case PhaseProjectDesign:
		required = Phase2RequiredKinds()
	case PhaseConstruction:
		// A project in construction has passed both Phase-1 and Phase-2 gates;
		// expose the full design baseline (Phase1 + Phase2) so the catalog row
		// shows meaningful progress rather than 0/0.
		required = append(Phase1RequiredKinds(), Phase2RequiredKinds()...)
	default:
		return 0, 0
	}
	total = len(required)
	for _, kind := range required {
		if slot, ok := slotPtr(&p, kind); ok && slot.Status == ReviewCommitted {
			committed++
		}
	}
	return committed, total
}

// projectUpdatedAt derives a catalog ordering timestamp from the aggregate. The git
// head-state has no stored row timestamp; the most-recent activity-git UpdatedAt is
// the freshest signal when present, else the zero time (the catalog then falls back
// to the project-id tiebreak in the sort). Cheap and deterministic.
func projectUpdatedAt(p Project) time.Time {
	var latest time.Time
	for _, g := range p.ActivityGit {
		if g.UpdatedAt.After(latest) {
			latest = g.UpdatedAt
		}
	}
	return latest
}

// ---------------------------------------------------------------------------
// Shared write path — the git analog of the Postgres applyMutation. Dedup-first,
// version guard, pure transition, then CAS-push (state + dedup record in ONE
// commit). A non-fast-forward push (the CAS loss) surfaces fwra.Conflict; the
// Manager's workflow re-reads and re-applies.
// ---------------------------------------------------------------------------

func (s *GitStore) applyMutation(
	ctx context.Context,
	op string,
	projectID ProjectID,
	expectedVersion Version,
	guard *footprint,
	cred RepoCredential,
	idempotencyKey fwra.IdempotencyKey,
	mode mutationMode,
	mutate func(p *Project) error,
) (Version, error) {
	return s.applyMutationOnBranchFiles(ctx, op, projectID, expectedVersion, guard, "", cred, idempotencyKey, mode, nil, mutate)
}

// applyMutationOnBranch is applyMutation parameterized by an OPTIONAL session-branch
// override (I-DESIGN-DISPATCH §2a). An EMPTY branch resolves the locator's default
// (main) — the original, unperturbed behavior every existing caller relies on. A
// non-empty branch resolves a per-branch GitStore handle so the CAS load + push ride
// over the session branch (the draft's branch), keeping the AwaitingReview thin-write
// coherent with the draft the Action committed there.
func (s *GitStore) applyMutationOnBranch(
	ctx context.Context,
	op string,
	projectID ProjectID,
	expectedVersion Version,
	guard *footprint,
	branch string,
	cred RepoCredential,
	idempotencyKey fwra.IdempotencyKey,
	mode mutationMode,
	mutate func(p *Project) error,
) (Version, error) {
	return s.applyMutationOnBranchFiles(ctx, op, projectID, expectedVersion, guard, branch, cred, idempotencyKey, mode, nil, mutate)
}

// applyMutationOnBranchFiles is applyMutationOnBranch that ALSO writes extraFiles (each
// keyed RELATIVE to statePathPrefix, e.g. "research/00-brief.txt") atomically in the SAME
// commit as project.json + the dedup record (F42). Only SetResearchInput passes non-nil
// extraFiles — the corpus files; every other verb passes nil and behaves identically to
// before. On a dedup hit (retry) the write short-circuits BEFORE any file is written, so
// the atomic first-write's files are what persist.
func (s *GitStore) applyMutationOnBranchFiles(
	ctx context.Context,
	op string,
	projectID ProjectID,
	expectedVersion Version,
	guard *footprint,
	branch string,
	cred RepoCredential,
	idempotencyKey fwra.IdempotencyKey,
	mode mutationMode,
	extraFiles map[string][]byte,
	mutate func(p *Project) error,
) (Version, error) {
	if projectID == "" {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate."+op+": zero projectID")
	}
	if idempotencyKey.IsZero() {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate."+op+": empty idempotencyKey")
	}
	auth, err := s.gitAuth(cred, op)
	if err != nil {
		return 0, err
	}
	repo, err := s.projectRepo(projectID, branch)
	if err != nil {
		return 0, err
	}

	// THE WRITE QUEUE spans read → apply → commit (FIX-006), so this verb's own read is
	// never older than its slot: among this process's state writers the only stale value a
	// conditional write can still carry is the CALLER's expectedVersion.
	release, err := s.enterWriteQueue(ctx, op, projectID, branch)
	if err != nil {
		return 0, err
	}
	defer release()

	// Load the subtree at the current branch tip (the observed CAS base). The dedup
	// probe runs against THIS fetched remote tip, never a stale local clone
	// (C-PA-R invariant i).
	snap, err := repo.ReadSubtree(ctx, statePathPrefix, auth)
	if err != nil {
		return 0, err
	}

	// STEP 0 — project-identity guard, BEFORE the dedup probe. It must run first: the
	// dedup ledger (applied_mutations/<key>.json) is keyed ONLY by idempotencyKey, with
	// NO projectID scoping in the record at all (appliedRecord carries no project field).
	// If a cross-project idempotencyKey collision ever landed a dedup hit for the WRONG
	// project, STEP 1 below would return rec.ResultVersion and short-circuit — reaching
	// neither this guard nor loadAggregateForMutation's decode/mode/version gates — the
	// exact same "fabricated success, nothing written, caller told it worked" shape the
	// CreateProject resume-probe gap had. Every current idempotencyKey minted in this
	// codebase embeds a Temporal-server-assigned WorkflowExecution.RunID (a fresh UUID
	// per workflow run, globally unique across the whole Temporal server — see
	// genActivityIdempotencyKey in each manager's activities.gen.go) or a freshly minted
	// uuid.NewString() (constructionmanager.go), so a real collision is not reachable
	// today; run the guard first anyway — it is a no-op for every legitimate same-project
	// call (matching or absent id) and costs nothing.
	if err := guardProjectIdentity(snap, op, projectID, s.repoDescription(projectID)); err != nil {
		return 0, err
	}

	// STEP 1 — dedup-first probe. A committed applied_mutations/<key>.json means a
	// prior attempt already landed: return its result_version, IGNORING
	// expectedVersion (a retry may re-pass a now-stale version; the dedup must win).
	if rec, found, derr := lookupAppliedInSnapshot(snap, idempotencyKey); derr != nil {
		return 0, derr
	} else if found {
		return rec.ResultVersion, nil
	}

	// STEPS 2–3 — decode + mode gate + version guard. On main a verb that names its
	// footprint is guarded by it (FIX-006 ruling 5: see FOOTPRINT GUARDS); a branch write,
	// and a verb whose precondition is the whole document (CreateProject), keep the exact
	// project-version guard. Main writes restamp the footprint ledger either way.
	onMain := branch == ""
	p, marks, err := loadAggregateGuarded(snap, op, projectID, expectedVersion, guard, onMain, mode)
	if err != nil {
		return 0, err
	}

	// STEP 4 — pure in-memory transition + version bump. The new Version is tip + 1 (the
	// exact guard made the tip equal expectedVersion; a footprint guard admits an older read).
	if mErr := mutate(&p); mErr != nil {
		return 0, mErr
	}
	p.Version++

	// STEP 5 — build the new subtree (whole project.json + ALL dedup records,
	// carrying forward the existing ones) and write the new dedup record in the SAME
	// commit (REWORK.3 same-commit coupling — atomic per git ref update).
	files, err := s.stateWriteFiles(snap, &p, idempotencyKey, op, extraFiles, onMain, marks)
	if err != nil {
		return 0, err
	}
	res, err := repo.CommitSubtree(ctx, statePathPrefix, files, snap.Base, commitMessage(op, idempotencyKey), auth)
	if err != nil {
		// A non-fast-forward CAS loss is already fwra.Conflict from the satellite.
		if errors.Is(err, fwgithub.ErrRefCASLost) {
			stateWriteCASLosses.Add(1)
		}
		return 0, err
	}
	_ = res // Base token is the satellite's; Version is the caller-visible token.
	return p.Version, nil
}

// stateWriteFiles is buildStateFiles plus, for a main write, the restamped footprint ledger.
func (s *GitStore) stateWriteFiles(snap fwgithub.GitSnapshot, p *Project, idempotencyKey fwra.IdempotencyKey, op string, extraFiles map[string][]byte, onMain bool, marks tipMarks) (map[string][]byte, error) {
	files, err := buildStateFiles(snap, p, idempotencyKey, p.Version, op, s.now(), extraFiles)
	if err != nil || !onMain {
		return files, err
	}
	return files, stampWriteMarks(files, marks, p.Version)
}

// ---------------------------------------------------------------------------
// THE ROW WRITE PATH (FIX-006).
//
// The per-activity verbs — activityExecutionAccess's eight mutators and
// gitActivityStatusAccess's two upserts — read and write ONE row of the aggregate. Their
// transitions consult nothing else in the document (pinned by the read-independence test in
// access_hooks_test.go), and the row carries its own CAS where two writers can meet
// (ActivityExecution.Version, withActivityVersion). Guarding them with the PROJECT version
// as well was false sharing: every sibling write bumped the one token, so every other
// sibling's next write was stale, and a fan-out wider than the workflow's retry bound
// exhausted it by construction (the M0-seal halt).
//
// So a row write asserts no project version. It is applied at the tip it reads, inside the
// project's write queue, and the Version it stamps is still tip+1 — the counter stays
// monotonic and every reader of it is unchanged. A ref-CAS lost to a writer OUTSIDE this
// process's queue (another pod, an in-process pusher that does not go through this RA such
// as the local merge step, the GitHub merge) is re-applied HERE, at the new tip, without a
// Temporal round-trip: the transition is pure over *Project with its clock captured
// outside, the dedup ledger is re-probed at every tip, and a lost CAS means the commit did
// not land, so a re-apply is a first apply.
//
// The CLASSIFICATION is load-bearing for the Manager. A Conflict from a row verb is now
// always the ROW's refusal (a stale held row version, an exited row, a decided round) —
// the caller's to resolve, so it is returned at once and never re-applied. Re-apply
// EXHAUSTION is not a refusal: it is returned as a retryable fwra.Transient, which the
// Activity RetryPolicy backs off and which never reaches the Manager's terminal-Conflict
// classifier (a Conflict on a row that did not move reads as terminal there).
// ---------------------------------------------------------------------------

// maxRowReapply bounds the in-RA re-apply of one row write after lost ref-CASes. It is
// generous because it only ever counts losses to writers outside this process's queue.
const maxRowReapply = 32

// rowReapplyJitter caps the pause before a re-apply. It is taken OUTSIDE the queue slot.
const rowReapplyJitter = 50 * time.Millisecond

// stateWriteCASLosses counts every ref-CAS this process's state writers lost (row and
// conditional paths alike). Inside one process the write queue makes it zero among them;
// it moves only when a writer outside the queue advanced the branch.
var stateWriteCASLosses atomic.Int64

// StateWriteCASLosses reports how many ref-CASes this process's state writes have lost
// since start. An operational counter and the regression test's probe of the write queue:
// with every state writer of a repo in one process it stays still under any fan-out.
func StateWriteCASLosses() int64 { return stateWriteCASLosses.Load() }

// StateWriteTestHooks are the two levers the regression tests need on the row write path
// and cannot reach through the contract: a smaller re-apply bound (to drive exhaustion) and
// a callback run after the tip is read and before the commit (to lose a CAS on purpose).
type StateWriteTestHooks struct {
	// MaxRowReapply, when > 0, replaces maxRowReapply.
	MaxRowReapply int
	// BeforeRowCommit, when non-nil, runs inside the queue slot between the read and the commit.
	BeforeRowCommit func()
}

var stateWriteTestHooks atomic.Pointer[StateWriteTestHooks]

// SetStateWriteTestHooks installs hooks for the row write path and returns the restore.
// TEST-ONLY: production never calls it, so the zero hooks (the shipped bounds) apply.
func SetStateWriteTestHooks(h StateWriteTestHooks) (restore func()) {
	prev := stateWriteTestHooks.Swap(&h)
	return func() { stateWriteTestHooks.Store(prev) }
}

func rowReapplyBound() int {
	if h := stateWriteTestHooks.Load(); h != nil && h.MaxRowReapply > 0 {
		return h.MaxRowReapply
	}
	return maxRowReapply
}

func beforeRowCommit() {
	if h := stateWriteTestHooks.Load(); h != nil && h.BeforeRowCommit != nil {
		h.BeforeRowCommit()
	}
}

// applyRowMutation is the row-scoped write: no expectedVersion, applied at the tip it reads
// inside the project's write queue, re-applied in-RA on a lost ref-CAS. See the section
// header for the contract it keeps.
func (s *GitStore) applyRowMutation(
	ctx context.Context,
	op string,
	projectID ProjectID,
	cred RepoCredential,
	idempotencyKey fwra.IdempotencyKey,
	mutate func(p *Project) error,
) (Version, error) {
	if projectID == "" {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate."+op+": zero projectID")
	}
	if idempotencyKey.IsZero() {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate."+op+": empty idempotencyKey")
	}
	auth, err := s.gitAuth(cred, op)
	if err != nil {
		return 0, err
	}
	repo, err := s.projectRepo(projectID, "")
	if err != nil {
		return 0, err
	}
	bound := rowReapplyBound()
	var lost error
	for attempt := 0; attempt <= bound; attempt++ {
		if attempt > 0 {
			// The pause is taken OUTSIDE the slot, and the re-apply re-enters at the tail.
			if err := sleepCtx(ctx, rowJitter(attempt)); err != nil {
				return 0, fwra.Wrap(fwra.Transient, err, "projectstate."+op+": cancelled while re-applying after a lost ref-CAS")
			}
		}
		v, err := s.applyRowOnce(ctx, op, projectID, repo, auth, idempotencyKey, mutate)
		if err == nil {
			return v, nil
		}
		if !errors.Is(err, fwgithub.ErrRefCASLost) {
			return 0, err
		}
		stateWriteCASLosses.Add(1)
		lost = err
	}
	return 0, fwra.Wrap(fwra.Transient, lost, fmt.Sprintf(
		"projectstate.%s: the branch kept advancing under %d re-applies of a row write (writers outside this process); retry the write",
		op, bound+1))
}

// applyRowOnce is one queued read → dedup → apply → commit of a row write.
func (s *GitStore) applyRowOnce(
	ctx context.Context,
	op string,
	projectID ProjectID,
	repo *fwgithub.GitStore,
	auth fwgithub.GitAuth,
	idempotencyKey fwra.IdempotencyKey,
	mutate func(p *Project) error,
) (Version, error) {
	release, err := s.enterWriteQueue(ctx, op, projectID, "")
	if err != nil {
		return 0, err
	}
	defer release()

	snap, err := repo.ReadSubtree(ctx, statePathPrefix, auth)
	if err != nil {
		return 0, err
	}
	// STEP 0 and STEP 1 exactly as the conditional path runs them (see there): identity
	// first, then the dedup probe at THIS tip — re-probed on every re-apply, so a write that
	// did land (a transport error after the push) is answered by its own record.
	if err := guardProjectIdentity(snap, op, projectID, s.repoDescription(projectID)); err != nil {
		return 0, err
	}
	if rec, found, derr := lookupAppliedInSnapshot(snap, idempotencyKey); derr != nil {
		return 0, derr
	} else if found {
		return rec.ResultVersion, nil
	}
	p, exists, err := decodeProjectFromSnapshot(snap, projectID)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.%s: no aggregate for project %s (create it first)", op, projectID))
	}
	// The row's own guard rides inside mutate; a refusal from it is returned untouched.
	if mErr := mutate(&p); mErr != nil {
		return 0, mErr
	}
	marks, err := loadTipMarks(snap, p.Version)
	if err != nil {
		return 0, err
	}
	p.Version++
	files, err := buildStateFiles(snap, &p, idempotencyKey, p.Version, op, s.now(), nil)
	if err != nil {
		return 0, err
	}
	// The row write restamps the footprint ledger too: it marks only its own row, which is
	// exactly why it no longer stales a conditional write on anything else.
	if err := stampWriteMarks(files, marks, p.Version); err != nil {
		return 0, err
	}
	beforeRowCommit()
	if _, err := repo.CommitSubtree(ctx, statePathPrefix, files, snap.Base, commitMessage(op, idempotencyKey), auth); err != nil {
		return 0, err
	}
	return p.Version, nil
}

// rowJitter is a small, attempt-scaled pause before a re-apply, so writers that lost to
// the same outside push do not re-read in lockstep.
func rowJitter(attempt int) time.Duration {
	n := min(time.Duration(attempt)*5*time.Millisecond, rowReapplyJitter)
	spread, err := rand.Int(rand.Reader, big.NewInt(int64(5*time.Millisecond)))
	if err != nil {
		return n // no entropy: the attempt-scaled pause alone still spreads the writers
	}
	return n + time.Duration(spread.Int64())
}

// sleepCtx sleeps d or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ---------------------------------------------------------------------------
// THE WRITE QUEUE (FIX-006). A per-repo+branch, in-process FIFO that every state write
// holds across read → apply → commit, so a herd of writers becomes a queue instead of a
// round of CAS losses with one winner. Package level, keyed by the CANONICAL repo + branch,
// so the facets' separate *GitStores over one repo share one queue. It is NOT interim: it
// stays when the platform's FIX-002 push lock goes, because it is what serialises
// read-modify-write on every topology (the push lock serialises only the push). The
// platform lock stays strictly INNER (this queue, then PushLocal inside CommitSubtree), and
// nothing inside a PushLocal callback calls this RA, so the two cannot deadlock.
//
// A FIFO by construction: waiters park on a ticket channel in arrival order. A waiter whose
// ctx ends leaves the line (its turn is skipped), so a timed-out Activity re-enters at the
// tail on Temporal's retry.
// ---------------------------------------------------------------------------

type writeQueue struct {
	mu      sync.Mutex
	busy    bool
	waiters []chan struct{}
}

var writeQueues = struct {
	mu sync.Mutex
	m  map[string]*writeQueue
}{m: map[string]*writeQueue{}}

func writeQueueFor(key string) *writeQueue {
	writeQueues.mu.Lock()
	defer writeQueues.mu.Unlock()
	q, ok := writeQueues.m[key]
	if !ok {
		q = &writeQueue{}
		writeQueues.m[key] = q
	}
	return q
}

// acquire waits its turn (FIFO) or until ctx is done.
func (q *writeQueue) acquire(ctx context.Context) error {
	q.mu.Lock()
	if !q.busy && len(q.waiters) == 0 {
		q.busy = true
		q.mu.Unlock()
		return nil
	}
	ticket := make(chan struct{})
	q.waiters = append(q.waiters, ticket)
	q.mu.Unlock()
	select {
	case <-ticket:
		return nil
	case <-ctx.Done():
		q.mu.Lock()
		for i, w := range q.waiters {
			if w == ticket {
				q.waiters = slices.Delete(q.waiters, i, i+1)
				q.mu.Unlock()
				return ctx.Err()
			}
		}
		q.mu.Unlock()
		// The turn was handed over in the same instant ctx ended: take it and pass it on.
		<-ticket
		q.release()
		return ctx.Err()
	}
}

// release hands the slot to the longest waiter, or frees it.
func (q *writeQueue) release() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiters) == 0 {
		q.busy = false
		return
	}
	next := q.waiters[0]
	q.waiters = q.waiters[1:]
	close(next) // busy stays true: ownership moves to next.
}

// enterWriteQueue takes projectID's write slot on branch ("" = the locator's default).
func (s *GitStore) enterWriteQueue(ctx context.Context, op string, projectID ProjectID, branch string) (func(), error) {
	q := writeQueueFor(s.writeQueueKey(projectID, branch))
	if err := q.acquire(ctx); err != nil {
		return nil, fwra.Wrap(fwra.Transient, err, "projectstate."+op+": cancelled while waiting for the project's write queue")
	}
	var once sync.Once
	return func() { once.Do(q.release) }, nil
}

// repoQueueKeyer is the OPTIONAL locator capability that names the physical repo + branch a
// project's writes land on, canonicalised, so every store over one repo shares one queue.
type repoQueueKeyer interface {
	WriteQueueKey(projectID ProjectID, branch string) string
}

// writeQueueKey is the queue a write joins: the locator's canonical repo+branch, or — for a
// locator that cannot name its repo — the project and branch, which still serialises every
// writer that shares this process's locator family.
func (s *GitStore) writeQueueKey(projectID ProjectID, branch string) string {
	if k, ok := s.locator.(repoQueueKeyer); ok {
		if key := k.WriteQueueKey(projectID, branch); key != "" {
			return key
		}
	}
	return "project:" + string(projectID) + "@" + branch
}

// canonicalRepoKey normalises a repo URL so every spelling of one repo is one key. A local
// repo (a file:// URL or a path) uses the platform's own lock-key rule (canonicalLocalPath:
// scheme stripped, absolute, symlinks resolved). A remote is lower-cased in its scheme and
// host, stripped of credentials, a trailing slash and a trailing ".git"; an scp-style
// remote (git@host:owner/repo) is rewritten to its ssh:// form first.
func canonicalRepoKey(repoURL string) string {
	u := strings.TrimSpace(repoURL)
	if isLocalRepoURL(u) {
		return "file://" + canonicalLocalPath(u)
	}
	if !strings.Contains(u, "://") {
		if at := strings.Index(u, "@"); at >= 0 {
			u = u[at+1:]
		}
		u = "ssh://" + strings.Replace(u, ":", "/", 1)
	}
	scheme, rest, _ := strings.Cut(u, "://")
	if at := strings.Index(rest, "@"); at >= 0 && at < strings.IndexByte(rest+"/", '/') {
		rest = rest[at+1:]
	}
	host, pathPart, _ := strings.Cut(rest, "/")
	pathPart = strings.TrimSuffix(strings.TrimSuffix(pathPart, "/"), ".git")
	return strings.ToLower(scheme) + "://" + strings.ToLower(host) + "/" + pathPart
}

// canonicalLocalPath is the platform's CanonicalLocalRepoPath rule (the FIX-002 push lock's
// key), restated here because that function ships in an infra-github release this module
// does not pin yet: the file:// scheme stripped, then Abs, EvalSymlinks (when the path
// resolves) and Clean, so the file:// form, the plain form and a symlink are ONE key.
// EARMARK: call fwgithub.CanonicalLocalRepoPath once the pin carries it.
func canonicalLocalPath(repoURL string) string {
	p := strings.TrimPrefix(strings.TrimSpace(repoURL), "file://")
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		abs = resolved
	}
	return filepath.Clean(abs)
}

// isLocalRepoURL mirrors the platform's local/remote split: a file:// URL or a filesystem
// path is local; anything with another scheme, or scp-like user@host:path, is remote.
func isLocalRepoURL(u string) bool {
	if strings.HasPrefix(u, "file://") {
		return true
	}
	if strings.Contains(u, "://") {
		return false
	}
	if i := strings.Index(u, ":"); i > 0 && !strings.Contains(u[:i], "/") && !strings.HasPrefix(u, "/") {
		return false
	}
	return true
}

// loadAggregateForMutation is applyMutationOnBranchFiles' STEP 2 + STEP 3,
// extracted verbatim. The project-identity guard (guardProjectIdentity) runs
// EARLIER, in applyMutationOnBranchFiles' STEP 0 — before the dedup probe, not
// here — so by the time this function runs, projectID is already known to either
// match the on-disk `id` or the document doesn't exist/carries no id yet. See STEP
// 0's comment in applyMutationOnBranchFiles for why it must precede the dedup
// probe (the dedup ledger has no per-project scoping at all).
//
// STEP 2 — decode the aggregate (or open a fresh one) and run the mode gate.
//
// STEP 3 — version guard (the same optimistic-concurrency check as Postgres; the
// Version lives in the committed project.json — invariant iv: derivable from repo
// state alone). The git ref-CAS at push time is the cross-process gate; this
// guard catches a stale caller even before the push.
func loadAggregateForMutation(snap fwgithub.GitSnapshot, op string, projectID ProjectID, expectedVersion Version, mode mutationMode) (Project, error) {
	p, exists, err := decodeProjectFromSnapshot(snap, projectID)
	if err != nil {
		return Project{}, err
	}
	if exists && mode == modeCreateOnly {
		return Project{}, fwra.New(fwra.Conflict, fmt.Sprintf("projectstate.%s: project %s already exists", op, projectID))
	}
	if !exists {
		if mode == modeRequireExisting {
			return Project{}, fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.%s: no aggregate for project %s (create it first)", op, projectID))
		}
		if expectedVersion != 0 {
			return Project{}, fwra.New(fwra.Conflict, fmt.Sprintf("projectstate.%s: no aggregate for project %s but expectedVersion %d != 0", op, projectID, expectedVersion))
		}
		p = Project{ID: projectID, Version: 0}
	}
	if p.Version != expectedVersion {
		return Project{}, fwra.New(fwra.Conflict, fmt.Sprintf("projectstate.%s: stale version for project %s: have %d, expected %d", op, projectID, p.Version, expectedVersion))
	}
	return p, nil
}

// ---------------------------------------------------------------------------
// FOOTPRINT GUARDS (FIX-006 ruling 5, folded in).
//
// A conditional whole-document write used to be guarded by the PROJECT Version: refused
// unless the tip still carried exactly the version its caller read. Every sibling row write
// moves that Version, so under a construction fan-out a conditional writer that reads,
// decides and writes — the facade's Pause/Resume and M0 revoke with 3 attempts, a child's
// slot commit or phase advance with 20 — queued behind sibling row writes on every attempt
// and lost every one (the review measured P2's revoke failing 2 of 5 runs). The row writes
// never touched anything those writers depend on: the guard was false sharing again, one
// level up from the row verbs' own (root cause 1).
//
// So a main-scoped conditional verb now names its FOOTPRINT — the members of the document
// its decision depends on (its slot, the pause, the phase, ...) — and is refused only when
// one of THOSE changed after the version its caller read. The check runs at the tip, inside
// the write queue, so nothing can land between it and the commit. A sibling row write cannot
// fail it; a genuinely conflicting change to the same footprint still refuses it with
// Conflict, exactly as before.
//
// WHAT CHANGED WHEN lives in a second state file, write_marks.json beside project.json: for
// every footprint key the project Version of the last RA write that changed it, and the
// digest of its bytes at the version the ledger describes. It is a separate file and not a
// member of project.json for one reason: the state document is 3-way merged (the activity
// and session branches), and only main's RA writes ever modify this file, so a merge always
// takes main's copy cleanly instead of adding a multi-line member for the envelope resolver
// to fight over. Every RA write on main restamps it in the same commit as the document.
//
// IT IS SELF-HEALING AND ONLY EVER CONSERVATIVE. A writer outside the RA (the local merge
// step, a GitHub merge, a hand edit) changes the document without restamping the ledger:
//   - when the tip's Version is not the one the ledger describes (or the ledger is absent or
//     unreadable: a document from before this change), every key is treated as changed AT
//     THE TIP — the old exact guard, for one write — and that write re-baselines the ledger;
//   - when the Version matches but a key's bytes differ from its recorded digest (a merge
//     restores main's version and keeps the branch's content), that key is treated as
//     changed at the tip.
//
// Either way a mark can only be RAISED to the tip, never lowered below a real change, so the
// guard refuses at least everything the exact guard would have refused for that footprint.
//
// Writes on a session BRANCH keep the exact project-version guard and never touch the
// ledger: no row writes ride a branch, so nothing there is starved, and leaving the file
// unchanged on the branch is what keeps its merge clean.
// ---------------------------------------------------------------------------

// writeMarksFile is the footprint ledger, relative to statePathPrefix.
const writeMarksFile = "write_marks.json"

// writeMarks is the ledger as committed.
type writeMarks struct {
	// Version is the project Version of the write that last stamped the ledger; the ledger
	// describes the document at exactly this version.
	Version Version `json:"version"`
	// Since is the version the ledger was (re)baselined at: a key it holds no entry for has
	// been absent and unchanged since then.
	Since Version `json:"since"`
	// DocDigest is the digest of the whole project.json the ledger describes, so a write on
	// an untouched tip need not re-digest it.
	DocDigest string `json:"docDigest"`
	// Marks is the per-footprint record, keyed by footprintKeys' names.
	Marks map[string]footprintMark `json:"marks"`
}

// footprintMark is one footprint key's record.
type footprintMark struct {
	// At is the project Version of the last write that changed the key.
	At Version `json:"at"`
	// Digest is the key's bytes' digest at the ledger's Version ("" = absent).
	Digest string `json:"digest,omitempty"`
}

// footprint is the set of document members a conditional verb's decision depends on. Keys
// name top-level members of project.json; for the per-entry maps ("slots",
// "activityExecution", "activityGit") a key is "<member>.<entry key>", and a prefix such as
// "slots." covers every entry. The ledger keys are DERIVED from the document, never listed
// by hand, so a member added later is tracked from its first write.
type footprint struct {
	keys     []string
	prefixes []string
}

func (f footprint) covers(key string) bool {
	if slices.Contains(f.keys, key) {
		return true
	}
	for _, p := range f.prefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// slotFootprintKey names one artifact slot's footprint key (slots are keyed by kind ordinal).
func slotFootprintKey(kind ArtifactKind) string {
	return "slots." + strconv.Itoa(int(kind))
}

// The per-verb footprints. Each says what the verb's caller decided on, so a change there
// after the caller's read refuses the write. phase rides along on most: it moves only on the
// seal, an advance or a revoke, never under a herd, and a write decided in another phase
// should not land.
var (
	// pauseFootprint: RecordOperatorPaused / RecordOperatorResumed. A pause or resume that
	// did not see the latest pause must not overwrite (or clear) it.
	pauseFootprint = footprint{keys: []string{"operatorPaused", "pauseReason", "phase"}}
	// reviewPolicyFootprint: RecordReviewPolicy replaces the whole policy it read.
	reviewPolicyFootprint = footprint{keys: []string{"reviewPolicy"}}
	// trackingFootprint: RecordTrackingPoint inserts into the progress record it read.
	trackingFootprint = footprint{keys: []string{"constructionProgress"}}
	// operatingModelFootprint / researchFootprint: the two Method inputs.
	operatingModelFootprint = footprint{keys: []string{"operatingModel", "phase"}}
	researchFootprint       = footprint{keys: []string{"research", "phase"}}
	// advancePhaseFootprint: the advance is decided on the phase AND every slot being
	// committed (the seal's precondition), so any slot change refuses it.
	advancePhaseFootprint = footprint{keys: []string{"phase"}, prefixes: []string{"slots."}}
)

// slotFootprint is the footprint of a verb on one artifact slot: CommitArtifactWithProvenance,
// StageArtifactForReviewOnBranch / SeedReviewCommentsOnBranch on main, AcknowledgeStaleBasis,
// and RecordSdpReviewOutcome (the SDP review slot). A commit also re-flags downstream slots
// stale, but it reads their status at the tip inside the queue, so they are not part of
// what its caller decided on.
func slotFootprint(kind ArtifactKind) *footprint {
	return &footprint{keys: []string{slotFootprintKey(kind), "phase"}}
}

func fp(f footprint) *footprint { return &f }

// footprintEnvelopeKeys are the store's own bookkeeping, never a footprint.
var footprintEnvelopeKeys = map[string]bool{"version": true, "updatedAt": true}

// footprintEntryMembers are the members tracked per entry rather than whole.
var footprintEntryMembers = map[string]bool{"slots": true, "activityExecution": true, "activityGit": true, "activityConstruction": true}

// digestBytes is the digest the ledger records.
func digestBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// footprintDigests splits a project.json into its footprint keys and digests each.
func footprintDigests(raw []byte) (map[string]string, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(top)+64)
	for k, v := range top {
		if footprintEnvelopeKeys[k] {
			continue
		}
		if footprintEntryMembers[k] {
			var entries map[string]json.RawMessage
			if err := json.Unmarshal(v, &entries); err == nil {
				for ek, ev := range entries {
					out[k+"."+ek] = digestBytes(ev)
				}
				continue
			}
		}
		out[k] = digestBytes(v)
	}
	return out, nil
}

// readWriteMarks decodes the ledger from snap; ok=false when it is absent or unreadable (the
// conservative case — never an error, so a damaged ledger degrades to the exact guard).
func readWriteMarks(snap fwgithub.GitSnapshot) (writeMarks, bool) {
	raw, ok := snap.Files[writeMarksFile]
	if !ok {
		return writeMarks{}, false
	}
	var wm writeMarks
	if err := json.Unmarshal(raw, &wm); err != nil || wm.Marks == nil {
		return writeMarks{}, false
	}
	return wm, true
}

// tipMarks is the ledger as it applies to the tip a write read: the effective "changed at"
// of every key, and the tip's per-key digests.
type tipMarks struct {
	tip     Version
	since   Version
	valid   bool
	at      map[string]Version
	digests map[string]string
}

// markAt is the effective version key last changed at, as of the tip.
func (m tipMarks) markAt(key string) Version {
	if !m.valid {
		return m.tip
	}
	if v, ok := m.at[key]; ok {
		return v
	}
	if _, present := m.digests[key]; present {
		return m.tip // a key the ledger never saw appeared outside the RA
	}
	return m.since
}

// loadTipMarks resolves the ledger against the tip's project.json (tipRaw, absent for a
// brand-new project) at tip Version.
func loadTipMarks(snap fwgithub.GitSnapshot, tip Version) (tipMarks, error) {
	m := tipMarks{tip: tip, since: tip, at: map[string]Version{}, digests: map[string]string{}}
	tipRaw, exists := snap.Files[projectFile]
	if !exists {
		m.valid = true // nothing exists yet, so nothing changed after any read
		return m, nil
	}
	wm, ok := readWriteMarks(snap)
	docDigest := digestBytes(tipRaw)
	if ok && wm.Version == tip && wm.DocDigest == docDigest {
		// The steady state: the tip is exactly what the ledger describes.
		m.valid, m.since = true, wm.Since
		for k, mk := range wm.Marks {
			m.at[k] = mk.At
			if mk.Digest != "" {
				m.digests[k] = mk.Digest
			}
		}
		return m, nil
	}
	digests, err := footprintDigests(tipRaw)
	if err != nil {
		return tipMarks{}, fwra.Wrap(fwra.ContractMisuse, err, "projectstate: digest project.json")
	}
	m.digests = digests
	if !ok || wm.Version != tip {
		// No ledger, or the document's Version moved outside the RA: every key is treated
		// as changed at the tip (the exact guard, for this one write).
		return m, nil
	}
	// The Version matches but the bytes do not: an outside writer (a merge) changed some
	// keys without bumping it. Those keys changed at the tip; the rest keep their marks.
	m.valid, m.since = true, wm.Since
	for k, mk := range wm.Marks {
		m.at[k] = mk.At
		if digests[k] != mk.Digest {
			m.at[k] = tip
		}
	}
	for k := range digests {
		if _, seen := wm.Marks[k]; !seen {
			m.at[k] = tip
		}
	}
	return m, nil
}

// guardFootprint is the conditional verb's STEP 3 on main: refused when expectedVersion is
// newer than the tip (no caller read that), or when any key of f changed after it.
func guardFootprint(op string, projectID ProjectID, expectedVersion Version, m tipMarks, f footprint) error {
	if expectedVersion > m.tip {
		return fwra.New(fwra.Conflict, fmt.Sprintf("projectstate.%s: stale version for project %s: have %d, expected %d (newer than the project)",
			op, projectID, m.tip, expectedVersion))
	}
	keys := slices.Concat(f.keys, slices.Collect(maps.Keys(m.digests)), slices.Collect(maps.Keys(m.at)))
	slices.Sort(keys)
	for _, k := range slices.Compact(keys) {
		if !f.covers(k) {
			continue
		}
		if at := m.markAt(k); at > expectedVersion {
			return fwra.New(fwra.Conflict, fmt.Sprintf(
				"projectstate.%s: stale version for project %s: %s changed at version %d, after the read at %d (have %d)",
				op, projectID, k, at, expectedVersion, m.tip))
		}
	}
	return nil
}

// stampWriteMarks adds the restamped ledger to a main write's file set: every key whose
// bytes this write changed is marked at newVersion, every other keeps its effective mark.
func stampWriteMarks(files map[string][]byte, m tipMarks, newVersion Version) error {
	newRaw := files[projectFile]
	digests, err := footprintDigests(newRaw)
	if err != nil {
		return fwra.Wrap(fwra.Infrastructure, err, "projectstate: digest the new project.json")
	}
	wm := writeMarks{Version: newVersion, Since: m.since, DocDigest: digestBytes(newRaw), Marks: map[string]footprintMark{}}
	if !m.valid {
		wm.Since = m.tip
	}
	keys := slices.Concat(slices.Collect(maps.Keys(digests)), slices.Collect(maps.Keys(m.digests)), slices.Collect(maps.Keys(m.at)))
	for _, k := range keys {
		if _, done := wm.Marks[k]; done {
			continue
		}
		at := m.markAt(k)
		if digests[k] != m.digests[k] {
			at = newVersion
		}
		if digests[k] == "" && at <= wm.Since {
			continue // absent and unchanged since the baseline: Since already answers for it
		}
		wm.Marks[k] = footprintMark{At: at, Digest: digests[k]}
	}
	b, err := json.MarshalIndent(wm, "", "  ")
	if err != nil {
		return fwra.Wrap(fwra.Infrastructure, err, "projectstate: encode write marks")
	}
	files[writeMarksFile] = b
	return nil
}

// loadAggregateGuarded selects the write's STEP 2–3: the footprint guard for a main-scoped
// verb that names one, the exact project-version guard otherwise; on main it also resolves
// the footprint ledger the write restamps.
func loadAggregateGuarded(snap fwgithub.GitSnapshot, op string, projectID ProjectID, expectedVersion Version, guard *footprint, onMain bool, mode mutationMode) (Project, tipMarks, error) {
	var marks tipMarks
	if guard != nil && onMain {
		p, err := loadAggregateForFootprint(snap, op, projectID, expectedVersion, mode, *guard, &marks)
		return p, marks, err
	}
	p, err := loadAggregateForMutation(snap, op, projectID, expectedVersion, mode)
	if err != nil || !onMain {
		return p, marks, err
	}
	marks, err = loadTipMarks(snap, p.Version)
	return p, marks, err
}

// loadAggregateForFootprint is loadAggregateForMutation for a main-scoped conditional verb
// that names its footprint: the same decode and mode gate, then guardFootprint at the tip
// instead of the exact project-version equality. The resolved ledger is returned through
// marks for the write to restamp.
func loadAggregateForFootprint(snap fwgithub.GitSnapshot, op string, projectID ProjectID, expectedVersion Version, mode mutationMode, f footprint, marks *tipMarks) (Project, error) {
	p, exists, err := decodeProjectFromSnapshot(snap, projectID)
	if err != nil {
		return Project{}, err
	}
	if !exists {
		// No document: the exact rules apply unchanged (mode gate, expectedVersion 0).
		p, err = loadAggregateForMutation(snap, op, projectID, expectedVersion, mode)
		if err != nil {
			return Project{}, err
		}
		*marks, err = loadTipMarks(snap, p.Version)
		return p, err
	}
	if mode == modeCreateOnly {
		return Project{}, fwra.New(fwra.Conflict, fmt.Sprintf("projectstate.%s: project %s already exists", op, projectID))
	}
	m, err := loadTipMarks(snap, p.Version)
	if err != nil {
		return Project{}, err
	}
	if err := guardFootprint(op, projectID, expectedVersion, m, f); err != nil {
		return Project{}, err
	}
	*marks = m
	return p, nil
}

// guardProjectIdentity refuses a mutation whose target projectID does not match the
// `id` already committed in the repo's project.json (applyMutationOnBranchFiles'
// STEP 0, before the dedup probe). It peeks the
// RAW on-disk id directly — deliberately BEFORE decodeProjectFromSnapshot runs,
// because that decoder stamps the CALLER's projectID onto the result and would
// otherwise erase the very mismatch this guard exists to catch. A missing
// project.json (fresh repo) or an empty `id` (pre-identity document / not yet
// created) is not a mismatch and passes through untouched.
//
// Classification: fwra.ContractMisuse, not fwra.Conflict. This is caller/infra
// misuse crossing a repo-identity boundary — the wrong project's caller writing
// into this repo — not an optimistic-concurrency race. A version Conflict is
// something a caller can legitimately resolve by re-reading the current version
// and reissuing the same logical mutation; an identity mismatch cannot be resolved
// that way — re-reading and retrying with the "corrected" version would just
// reproduce the identical mismatch (and, worse, a caller/framework layer that
// treats Conflict as auto-retryable-after-refresh would spin forever). Both Kinds
// report DefaultRetryable()==false at the fwra layer, but ContractMisuse is the one
// this codebase already reserves for terminal, human-recovery-gate failures (see
// decodeProjectDoc's malformed-JSON / malformed-slot classification just below,
// "QA F36": retry cannot fix bytes already at rest).
func guardProjectIdentity(snap fwgithub.GitSnapshot, op string, projectID ProjectID, repoDesc string) error {
	raw, ok := snap.Files[projectFile]
	if !ok {
		return nil // no committed document yet — nothing to protect.
	}
	var head struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		// Malformed JSON is surfaced properly (as fwra.ContractMisuse) by
		// decodeProjectFromSnapshot immediately after this guard runs; swallow it
		// here rather than duplicate that classification.
		return nil
	}
	if head.ID != "" && head.ID != string(projectID) {
		return fwra.New(fwra.ContractMisuse, fmt.Sprintf(
			"projectstate.%s: refusing to write project %s into repo %s, which already holds a document for project %s (identity mismatch — no retry can fix this; check for cross-project worker/namespace contamination)",
			op, projectID, repoDesc, head.ID))
	}
	return nil
}

// ---------------------------------------------------------------------------
// Snapshot codec — project.json + applied_mutations/*.json.
// ---------------------------------------------------------------------------

// projectDoc is the on-infrastructure JSON shape of the whole Project aggregate.
// It mirrors the head-state fields; the typed-model slots are encoded with the
// SAME kind-discriminated envelope the Postgres JSONB codec uses (slotJSON), so
// the two substrates serialize a slot identically and a model round-trips across
// either store.
type projectDoc struct {
	ID       string         `json:"id"`
	Version  int64          `json:"version"`
	Phase    int            `json:"phase"`
	Owner    string         `json:"owner"`
	Name     string         `json:"name"`
	Research ResearchCorpus `json:"research"`
	// OperatingModel is the project-level WHO-OPERATES choice (selfOperated |
	// archistratorOperated), founder ruling 2026-07-05. omitempty so a project.json
	// that pre-dates the field decodes cleanly as the empty value — decodeProjectDoc
	// then defaults it to selfOperated (the back-compat operating model).
	OperatingModel OperatingModel      `json:"operatingModel,omitempty"`
	Slots          map[string]slotJSON `json:"slots"`
	// ActivityGit is the per-activity git-forward head-state (D-PA-GIT, GIT.1),
	// keyed by ActivityID. Omitted entirely until the first Record* git verb
	// populates it (the additive populated-in-Phase-3 posture). The map value's
	// JSON shape is ActivityGitStatus directly — every field is a JSON scalar /
	// time.Time, no provider lexeme.
	ActivityGit map[string]ActivityGitStatus `json:"activityGit,omitempty"`
	// ActivityExecution is the per-activity execution record, keyed by ActivityID.
	// Omitted entirely until the first OpenActivity populates it (same additive posture
	// as ActivityGit). The map value's JSON shape is ActivityExecution directly.
	ActivityExecution map[string]ActivityExecution `json:"activityExecution,omitempty"`
	// LegacyActivityConstruction is the PRE-RENAME member, READ (never written) so a
	// document committed before stage 3's one wire break keeps its rows until
	// `cmd/migrate-activity-execution` (task 9) rewrites them. decodeProjectDoc falls back
	// to it only when activityExecution is absent, so a migrated document never consults
	// it; encodeProjectDoc never populates it, so nothing ever writes it back. DELETED in
	// stage 6 with LegacyActivityConstructionRow.
	LegacyActivityConstruction map[string]LegacyActivityConstructionRow `json:"activityConstruction,omitempty"`
	// ConstructionProgress is the project-level tracking snapshot (Task 1 parity).
	// Omitted until seeded.
	ConstructionProgress *ConstructionProgress `json:"constructionProgress,omitempty"`
	// ServiceContracts is the per-component typed service-contract corpus, keyed by
	// component name. Omitted until seeded.
	ServiceContracts map[string]ServiceContract `json:"serviceContracts,omitempty"`
	// PhaseArtifacts holds the typed phase-scoped artifacts produced during Phase-3
	// construction (SRS, test plans, integration notes, UI designs, etc.). Omitted until
	// the first RecordPhaseArtifactProduced call populates it.
	PhaseArtifacts *PhaseArtifacts `json:"phaseArtifacts,omitempty"`
	// TestingState holds the project-level testing artifacts produced by N-* activities
	// (system test plan, harness, perf rig, quality gates, test runs, defects). Omitted
	// until the first testing activity produces output.
	TestingState *TestingState `json:"testingState,omitempty"`
	// UpstreamDefects: see Project.UpstreamDefects. Omitted until a draft reports one.
	UpstreamDefects []UpstreamDefectReport `json:"upstreamDefects,omitempty"`
	// OperatorPaused is set when an operator pauses the project's construction
	// (RecordOperatorPaused). Omitted when false so older project.json documents
	// decode cleanly as the zero value (false = not paused).
	OperatorPaused bool `json:"operatorPaused,omitempty"`
	// PauseReason is the operator-supplied reason for the pause.
	PauseReason string `json:"pauseReason,omitempty"`
	// ReviewPolicy is the per-project committed configuration of which phases require
	// human approval. Omitted when empty so existing project.json documents decode as
	// the zero value (inert — no phases gated).
	ReviewPolicy ReviewPolicy `json:"reviewPolicy"`
	// RuleWaivers: see Project.RuleWaivers. Omitted when the project waives nothing.
	RuleWaivers []RuleWaiver `json:"ruleWaivers,omitempty"`
	// ModuleDir is the repo-relative directory holding the project's Go module
	// (server/go.mod). Empty means the repo root, the scaffold default.
	ModuleDir string `json:"moduleDir,omitempty"`
	// WorkspaceRepos: see Project.WorkspaceRepos.
	WorkspaceRepos []WorkspaceRepo `json:"workspaceRepos,omitempty"`
	// Regenerate: see Project.Regenerate.
	Regenerate []ModuleRegeneration `json:"regenerate,omitempty"`
	// UpdatedAt is the server-resolved timestamp of the last committed state
	// mutation (set by buildStateFiles on every write). omitempty so existing
	// project.json documents that pre-date this field decode cleanly as the zero
	// time — the catalog falls back to the ActivityGit tiebreak or projectID sort
	// for those. Populated once a mutation is applied after this field was added.
	UpdatedAt time.Time `json:"updatedAt"`
}

// appliedRecord is the committed dedup record (REWORK.3). ResultVersion is the
// load-bearing field — the Version the original attempt returned, so a retry
// returns the identical result without a second state commit.
type appliedRecord struct {
	IdempotencyKey string  `json:"idempotencyKey"`
	ResultVersion  Version `json:"resultVersion"`
	Verb           string  `json:"verb"`
}

// decodeProjectFromSnapshot decodes project.json from the state subtree. exists=false
// (no project.json) means the aggregate has never been created.
func decodeProjectFromSnapshot(snap fwgithub.GitSnapshot, projectID ProjectID) (Project, bool, error) {
	raw, ok := snap.Files[projectFile]
	if !ok {
		return Project{}, false, nil
	}
	return decodeProjectDoc(raw, projectID)
}

// decodeProjectDoc is the shared raw-bytes → Project decoder over the canonical
// projectDoc shape + the substrate-neutral slot codec. It is the SINGLE codec used
// by both the live git store (decodeProjectFromSnapshot) and the out-of-process CI
// validator (DecodeProjectJSON), so the `.aiarch/state/project.json` on-disk shape
// has exactly one reader — no fork.
func decodeProjectDoc(raw []byte, projectID ProjectID) (Project, bool, error) {
	var doc projectDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		// A committed project.json that will not parse is MALFORMED COMMITTED STATE, not a
		// transient infrastructure blip: retry cannot fix bytes already at rest on a commit
		// (QA F36). Classify it TERMINAL (ContractMisuse) so the Manager's read-back retry
		// policy stops looping and routes it to the human recovery gate.
		return Project{}, false, fwra.Wrap(fwra.ContractMisuse, err, "projectstate: decode project.json")
	}
	// The caller's projectID is the identity (the repo the document lives in); a
	// caller that has none — a tool reading a checkout — takes the document's own id.
	if projectID == "" {
		projectID = ProjectID(doc.ID)
	}
	p := Project{
		ID:       projectID,
		Version:  Version(doc.Version),
		Phase:    Phase(doc.Phase),
		Owner:    OwnerScope(doc.Owner),
		Name:     doc.Name,
		Research: doc.Research,
		// PRE-FIELD BACK-COMPAT (founder ruling 2026-07-05): a project.json committed
		// before OperatingModel existed decodes as the EMPTY value, preserved VERBATIM
		// here so the encode → decode → encode round-trip stays byte-identical (the
		// ServiceContract round-trip invariant). Readers interpret an empty model as the
		// DEFAULT (selfOperated) via OperatingModel.OrDefault — the prompts and the wire
		// mapping do exactly that — so an existing project behaves as self-operated
		// without a lazy on-read rewrite. Fresh projects are born explicit (CreateProject
		// seeds selfOperated), so only pre-field legacy documents are ever empty.
		OperatingModel: doc.OperatingModel,
		ActivityGit:    doc.ActivityGit,
		// READ-BOTH, WRITE-NEW (stage 3's one wire break). A document the migration has
		// not reached yet carries only the legacy member, and reading nothing from it
		// would be a silent loss of every recorded activity — so it is carried forward
		// through LegacyActivityConstructionRow, which is the only typed reader the five
		// derived members still have. The new member WINS where both are present, because
		// a migrated document is the authority on itself.
		ActivityExecution:    activityExecutionOrLegacy(doc.ActivityExecution, doc.LegacyActivityConstruction),
		ConstructionProgress: doc.ConstructionProgress,
		ServiceContracts:     doc.ServiceContracts,
		PhaseArtifacts:       doc.PhaseArtifacts,
		TestingState:         doc.TestingState,
		UpstreamDefects:      doc.UpstreamDefects,
		OperatorPaused:       doc.OperatorPaused,
		PauseReason:          doc.PauseReason,
		ReviewPolicy:         doc.ReviewPolicy,
		RuleWaivers:          doc.RuleWaivers,
		ModuleDir:            doc.ModuleDir,
		WorkspaceRepos:       doc.WorkspaceRepos,
		Regenerate:           doc.Regenerate,
		UpdatedAt:            doc.UpdatedAt,
	}
	if err := checkActivityExecutionKeys(p.ActivityExecution); err != nil {
		return Project{}, false, err
	}
	if err := checkOwnedPaths(p.WorkspaceRepos, p.ServiceContracts); err != nil {
		return Project{}, false, err
	}
	if err := checkRegenerations(p.Regenerate, p.WorkspaceRepos); err != nil {
		return Project{}, false, err
	}
	if err := decodeSlotsMap(doc.Slots, &p); err != nil {
		// A committed slot model that will not decode — e.g. free prose in a CLOSED-ENUM
		// field (a Trigger/Axis/CallMode wire name), a type mismatch — is MALFORMED
		// COMMITTED STATE, terminal by construction: no amount of retry decodes the same
		// bytes differently (QA F36). Classify it TERMINAL (ContractMisuse), carrying the
		// decode diagnostic, so the Manager read-back stops the infinite retry loop and
		// lands the session at the human StageDraftFailed gate WITH this reason visible.
		return Project{}, false, fwra.Wrap(fwra.ContractMisuse, err, "projectstate: decode slots")
	}
	return p, true, nil
}

// checkActivityExecutionKeys refuses a stored execution row whose ActivityID
// is non-empty and differs from its map key (Task 8 review, item 2).
//
// The map key IS the row's identity. ResolveConstructionRow classifies name-first,
// from the activity-list item joined by that key, and the construction view keys
// every row by it. Other readers still read r.ActivityID. Nothing enforced that the
// two agree: a hand edit or a buggy writer could store row "C-b" under key "C-a",
// and the two paths would then disagree about which activity the row is, with no
// error anywhere. That is MALFORMED COMMITTED STATE, so it is terminal
// (ContractMisuse) like every other decode failure here (QA F36).
//
// An EMPTY ActivityID is allowed. The only writer, upsertActivityExecution,
// stamps it from the key, but a legacy row born before that stamp may carry none,
// and it names no other activity. Keys are checked in sorted order, so the error
// is deterministic.
func checkActivityExecutionKeys(rows map[string]ActivityExecution) error {
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		if id := rows[key].ActivityID; id != "" && id != key {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf(
				"projectstate: decode project.json: activityExecution[%q] carries activityID %q, but the map key is the row's identity",
				key, id))
		}
	}
	return nil
}

// checkOwnedPaths refuses a service contract whose ownedPaths entry is not a clean
// module-relative directory, overlaps any contract's goPackage, or overlaps another
// contract's ownedPaths entry. Contracts and entries are visited in sorted order, so
// the error is deterministic. Malformed committed state is terminal (ContractMisuse).
func checkOwnedPaths(repos []WorkspaceRepo, contracts map[string]ServiceContract) error {
	if err := checkWorkspaceRepos(repos); err != nil {
		return err
	}
	declared := make(map[string]bool, len(repos))
	for _, r := range repos {
		declared[r.ID] = true
	}
	keys := slices.Sorted(maps.Keys(contracts))
	for _, key := range keys {
		for _, e := range contracts[key].OwnedPaths {
			op, err := parseOwnedPath(e)
			if err != nil {
				return ownedPathRefusal(key, e, err.Error())
			}
			if ws, ok := op.(inWorkspaceRepo); ok && !declared[ws.Repo] {
				return ownedPathRefusal(key, e, fmt.Sprintf("names workspace repo %q, which the project does not declare", ws.Repo))
			}
			for _, other := range keys {
				if why := ownedPathOverlapProblem(key, op, other, contracts[other]); why != "" {
					return ownedPathRefusal(key, e, why)
				}
			}
		}
	}
	return nil
}

// WorkspaceRepo declares one sibling repo of the project's own that a service contract's
// ownedPaths may name. ID is the plain name an ownedPaths entry qualifies its directory with
// ("@<ID>/<dir>"); RelPath is the repo's checkout relative to the project's repo
// (e.g. "../archistrator-platform"), resolved by the venue, never by an edit-scope glob.
type WorkspaceRepo struct {
	ID      string `json:"id"`
	RelPath string `json:"relPath"`
	// Regenerate are this repo's module regenerations (ruling C); each Dir is relative to
	// this repo. See ModuleRegeneration. Omitted when empty.
	Regenerate []ModuleRegeneration `json:"regenerate,omitempty"`
}

// ModuleRegeneration is one command that regenerates a module's derived files (ruling C): a
// pin bump's `go mod tidy`, or a repo's own `go run ./cmd/gen-scaffold-mod`. The project
// declares it per repo/module; construction agents are offline, so the job's gate runs it
// OUTSIDE the sandbox and commits what it changed. Dir is the directory it runs in, relative
// to its repo (the project's own, or the WorkspaceRepo declaring it): slash form, clean, local.
// Argv is the command, one word per element; never empty and never holding an empty word.
type ModuleRegeneration struct {
	Dir  string   `json:"dir"`
	Argv []string `json:"argv"`
}

// moduleRegenerationProblem is why r is not admitted, or "".
func moduleRegenerationProblem(r ModuleRegeneration) string {
	switch {
	case r.Dir == "":
		return "dir must not be empty"
	case strings.Contains(r.Dir, `\`) || path.Clean(r.Dir) != r.Dir:
		return fmt.Sprintf("dir %q must be a clean slash-form path", r.Dir)
	case path.IsAbs(r.Dir) || r.Dir == ".." || strings.HasPrefix(r.Dir, "../"):
		return fmt.Sprintf("dir %q must be local to its repo (no leading \"/\", no \"..\")", r.Dir)
	case len(r.Argv) == 0:
		return "argv must not be empty"
	}
	if slices.Contains(r.Argv, "") {
		return "argv must not hold an empty word"
	}
	return ""
}

// checkRegenerations refuses a regenerate list (the project's own, then each workspace repo's)
// holding an entry moduleRegenerationProblem refuses.
func checkRegenerations(own []ModuleRegeneration, repos []WorkspaceRepo) error {
	for i, r := range own {
		if why := moduleRegenerationProblem(r); why != "" {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf(
				"projectstate: decode project.json: regenerate[%d] %s", i, why))
		}
	}
	for _, repo := range repos {
		for i, r := range repo.Regenerate {
			if why := moduleRegenerationProblem(r); why != "" {
				return fwra.New(fwra.ContractMisuse, fmt.Sprintf(
					"projectstate: decode project.json: workspaceRepos[%q].regenerate[%d] %s", repo.ID, i, why))
			}
		}
	}
	return nil
}

// ownedPathEntry is one ownedPaths entry: a directory of the project's own repo (module-relative)
// or a directory of a declared workspace repo (repo-relative). The wire form is a string: a
// plain directory, or "@<repo>/<dir>".
//
//sumtype:decl
type ownedPathEntry interface {
	// String is the wire form.
	String() string
	ownedPath()
}

// inProject is an ownedPaths directory inside the project's own module.
type inProject struct{ Path string }

// inWorkspaceRepo is an ownedPaths directory inside the declared workspace repo Repo.
type inWorkspaceRepo struct{ Repo, Path string }

func (inProject) ownedPath()       {}
func (inWorkspaceRepo) ownedPath() {}

func (o inProject) String() string { return o.Path }

func (o inWorkspaceRepo) String() string { return "@" + o.Repo + "/" + o.Path }

// workspaceRepoPrefix opens a repo-qualified ownedPaths entry.
const workspaceRepoPrefix = "@"

// parseOwnedPath reads one ownedPaths wire entry into the sum, refusing a directory that is
// not clean (see ownedPathShapeProblem). It does not know which workspace repos the project
// declares; checkOwnedPaths holds that.
func parseOwnedPath(entry string) (ownedPathEntry, error) {
	rest, ok := strings.CutPrefix(entry, workspaceRepoPrefix)
	if !ok {
		if why := ownedPathShapeProblem(entry); why != "" {
			return nil, errors.New(why)
		}
		return inProject{Path: entry}, nil
	}
	repo, dir, found := strings.Cut(rest, "/")
	if !found || repo == "" {
		return nil, errors.New(`must be "@<repo>/<dir>"`)
	}
	if why := ownedPathShapeProblem(dir); why != "" {
		return nil, errors.New(why)
	}
	return inWorkspaceRepo{Repo: repo, Path: dir}, nil
}

// workspaceRepoIDPattern is a workspace repo id: a plain name, so it can neither alias another
// repo ("." / ".."), nor qualify a path ("@<id>/<dir>": no "@", "/" or ":"), nor hold a control
// character. The agentic-job RA, which reads the declaration itself (it imports no other
// component), holds the same pattern.
var workspaceRepoIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// workspaceRepoProblem is why a workspaceRepos entry is not admitted, or "": the id is a plain
// name, and the relPath is exactly "../<name>", a clean sibling of the project's repo (never the
// repo's parent, a descendant, an unclean spelling or an absolute path). The venue resolves the
// path and opens write access to it, so only the sibling spelling is admitted; the RA also
// checks the resolved target against the project's own repo, which only it knows the path of.
func workspaceRepoProblem(r WorkspaceRepo) string {
	if !workspaceRepoIDPattern.MatchString(r.ID) {
		return fmt.Sprintf("workspaceRepos id %q must be a plain name", r.ID)
	}
	if r.RelPath == "" || path.IsAbs(r.RelPath) {
		return fmt.Sprintf("workspaceRepos[%q].relPath %q must be relative to the project's repo", r.ID, r.RelPath)
	}
	name, ok := strings.CutPrefix(r.RelPath, "../")
	if !ok || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) ||
		strings.ContainsFunc(name, unicode.IsControl) || path.Clean(r.RelPath) != r.RelPath {
		return fmt.Sprintf("workspaceRepos[%q].relPath %q must be a sibling of the project's repo, exactly \"../<name>\"", r.ID, r.RelPath)
	}
	return ""
}

// checkWorkspaceRepos refuses a workspaceRepos list holding an entry workspaceRepoProblem refuses,
// an id declared twice, or one repo declared under two ids (two ids owning one directory would
// defeat the one-owner overlap rule below).
func checkWorkspaceRepos(repos []WorkspaceRepo) error {
	seen, seenPath := map[string]bool{}, map[string]string{}
	for _, r := range repos {
		if why := workspaceRepoProblem(r); why != "" {
			return fwra.New(fwra.ContractMisuse, "projectstate: decode project.json: "+why)
		}
		if seen[r.ID] {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf(
				"projectstate: decode project.json: workspaceRepos id %q is declared twice", r.ID))
		}
		if other, dup := seenPath[r.RelPath]; dup {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf(
				"projectstate: decode project.json: workspaceRepos %q and %q both name the repo %q", other, r.ID, r.RelPath))
		}
		seen[r.ID], seenPath[r.RelPath] = true, r.ID
	}
	return nil
}

func ownedPathRefusal(key, entry, why string) error {
	return fwra.New(fwra.ContractMisuse, fmt.Sprintf(
		"projectstate: decode project.json: serviceContracts[%q].ownedPaths entry %q %s", key, entry, why))
}

// ownedPathShapeProblem is why e is not a clean module-relative directory, or "".
func ownedPathShapeProblem(e string) string {
	switch {
	case e == "" || e == ".":
		return `must name a directory, not "." or empty`
	case path.IsAbs(e):
		return "must be module-relative, not absolute"
	case strings.HasSuffix(e, "/"):
		return "must not end with a slash"
	case strings.ContainsAny(e, `*?[\`):
		return `must not contain a wildcard character (* ? [ \)`
	case slices.Contains(strings.Split(e, "/"), ".."):
		return `must not contain ".."`
	case path.Clean(e) != e:
		return "must be a clean path (path.Clean(entry) == entry)"
	}
	return ""
}

// ownedPathOverlapProblem is why entry e of contract key overlaps the goPackage or an
// ownedPaths entry of contract other (itself excluded), or "".
func ownedPathOverlapProblem(key string, e ownedPathEntry, other string, sc ServiceContract) string {
	if in, ok := e.(inProject); ok && sc.GoPackage != "" && pathsOverlap(in.Path, sc.GoPackage) {
		return fmt.Sprintf("overlaps the goPackage %q of contract %q, which already owns that package", sc.GoPackage, other)
	}
	for _, raw := range sc.OwnedPaths {
		o, err := parseOwnedPath(raw)
		if err != nil || (other == key && o == e) {
			continue // a malformed entry is refused on its own visit
		}
		if sameTreeOverlap(e, o) {
			return fmt.Sprintf("overlaps ownedPaths entry %q of contract %q; a directory is owned by one contract", raw, other)
		}
	}
	return ""
}

// sameTreeOverlap is whether a and b are directories of the same repo (or both the
// project's own) that are equal or nested.
func sameTreeOverlap(a, b ownedPathEntry) bool {
	switch av := a.(type) {
	case inProject:
		bv, ok := b.(inProject)
		return ok && pathsOverlap(av.Path, bv.Path)
	case inWorkspaceRepo:
		bv, ok := b.(inWorkspaceRepo)
		return ok && av.Repo == bv.Repo && pathsOverlap(av.Path, bv.Path)
	}
	return false
}

// pathsOverlap is whether a and b are equal, or one is a directory inside the other.
func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// DecodeProjectJSON decodes a raw `.aiarch/state/project.json` document into the
// Project head-state aggregate. It is the exported seam the out-of-process CI
// validator consumes (historically the cmd/aiarch-validate CLI; since 2026-06-16 the
// `framework-go/methodcheck` go-test gate reads the same on-disk shape): a checked-out
// repo's committed typed state is read off disk and decoded through the SAME codec the
// live store uses, so the CI check validates the identical typed models the server
// would — the rule-set stays the single source of truth and the on-disk JSON shape has
// one reader.
//
// It deliberately takes NO RepoCredential, git satellite, or context: the CI
// validator runs over a checked-out working tree with no provider I/O. The
// aggregate ID is irrelevant to the cross-artifact rules (they read the typed
// slot models, never p.ID); callers that have no logical id may pass the zero
// ProjectID. ok=false means the bytes carried no project document.
func DecodeProjectJSON(raw []byte, projectID ProjectID) (Project, bool, error) {
	if len(raw) == 0 {
		return Project{}, false, nil
	}
	return decodeProjectDoc(raw, projectID)
}

// EncodeProjectJSON serializes a Project aggregate to the canonical
// `.aiarch/state/project.json` document shape — the exact inverse of
// DecodeProjectJSON, over the SAME projectDoc codec the live git store commits.
// It is the seam tooling/tests use to MATERIALIZE committed typed state on disk
// without the git satellite (e.g. the CI validator's regression fixtures), so the
// on-disk JSON shape has one writer as well as one reader.
func EncodeProjectJSON(p Project) ([]byte, error) {
	return encodeProjectDoc(&p, time.Time{})
}

// admit is Tier 0 admission: the document, as it would be committed, must be loadable by
// every consumer that reads project.json before anything else does. It runs over the bytes the
// write path already encoded (it must not encode a second time). Three loaders must accept
// it, and every problem each reports is carried in the refusal so the caller can fix them in
// one pass:
//
//   - projectmodel.Load, the loader every generator runs first (its error lists every
//     Problem, one per line, each led by its closed PM-* code);
//   - methodcheck.DecodeProject, the structural envelope the Method rules read;
//   - methodcheck.DeriveScenarios, the scenario derivation the test generators consume.
//
// A refusal is terminal (ContractMisuse): re-applying the same mutation cannot succeed, and
// nothing has been written when it is returned.
func admit(raw []byte) error {
	if _, err := projectmodel.Load(raw); err != nil {
		return fwra.Wrap(fwra.ContractMisuse, err, "projectstate: refused: the state is not loadable by the generators (Tier 0)")
	}
	mp, ok, err := methodcheck.DecodeProject(raw)
	if err != nil {
		return fwra.Wrap(fwra.ContractMisuse, err, "projectstate: refused: the state does not decode (Tier 0)")
	}
	if !ok {
		return nil
	}
	if _, err := methodcheck.DeriveScenarios(mp); err != nil {
		return fwra.Wrap(fwra.ContractMisuse, err, "projectstate: refused: the scenario derivation fails over the state (Tier 0)")
	}
	return nil
}

// lookupAppliedInSnapshot probes the committed dedup records for idempotencyKey.
func lookupAppliedInSnapshot(snap fwgithub.GitSnapshot, key fwra.IdempotencyKey) (appliedRecord, bool, error) {
	path := appliedFileRel(key)
	raw, ok := snap.Files[path]
	if !ok {
		return appliedRecord{}, false, nil
	}
	var rec appliedRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return appliedRecord{}, false, fwra.Wrap(fwra.Infrastructure, err, "projectstate: decode applied_mutation")
	}
	return rec, true, nil
}

// buildStateFiles assembles the FULL state subtree for the next commit: the
// rewritten project.json, every PRE-EXISTING dedup record (carried forward so the
// whole-subtree write does not drop history), and the NEW dedup record for this
// mutation — all in one file set the satellite commits atomically.
// now is the server-resolved mutation timestamp stamped into projectDoc.UpdatedAt.
func buildStateFiles(snap fwgithub.GitSnapshot, p *Project, key fwra.IdempotencyKey, resultVersion Version, op string, now time.Time, extraFiles map[string][]byte) (map[string][]byte, error) {
	files := map[string][]byte{}
	// Carry forward existing dedup records AND corpus files (whole-subtree write semantics:
	// CommitSubtree removeDirAll's the prefix, so anything not in `files` is deleted). The
	// research/ corpus files (F42) must survive EVERY unrelated mutation — like the dedup
	// ledger — so a stage/commit/reject never wipes the corpus a prior SetResearchInput wrote.
	for path, b := range snap.Files {
		if strings.HasPrefix(path, appliedMutationsDir+"/") || strings.HasPrefix(path, researchDir+"/") || path == writeMarksFile {
			files[path] = b
		}
	}
	// Merge the mutation's own extra files (F42: SetResearchInput's fresh corpus). These
	// OVERWRITE any carried-forward file at the same key (a re-provisioned corpus supersedes
	// the old), keeping the corpus files + project.json pointer coherent in ONE commit.
	maps.Copy(files, extraFiles)
	// Encode the rewritten aggregate, stamping the mutation time into the doc.
	pj, err := encodeProjectDoc(p, now)
	if err != nil {
		return nil, err
	}
	// TIER 0 ADMISSION (FPC Plan 1, Task 1.4): this is the one function every git write of
	// project.json passes through, so a document no generator can load never reaches a commit.
	if err := admit(pj); err != nil {
		return nil, err
	}
	files[projectFile] = pj
	// The new dedup record (same commit as the state change).
	rec := appliedRecord{IdempotencyKey: string(key), ResultVersion: resultVersion, Verb: op}
	rb, err := json.Marshal(rec)
	if err != nil {
		return nil, fwra.Wrap(fwra.Infrastructure, err, "projectstate: encode applied_mutation")
	}
	files[appliedFileRel(key)] = rb
	return files, nil
}

// appliedFileRel is the prefix-relative path of a dedup record under the managed
// state subtree (applied_mutations/<encoded-key>.json).
func appliedFileRel(key fwra.IdempotencyKey) string {
	return appliedMutationsDir + "/" + encodeKeyFilename(key) + ".json"
}

// encodeKeyFilename maps an idempotency key (or any opaque string) to a
// filesystem-safe base file name (NO extension): lowercase base32 (no padding) of the
// key bytes. Base32 keeps it compact AND case-insensitive-filesystem-safe (REWORK.3
// "filesystem-safe encoding of the key"). Callers append the extension. (Formerly in
// gitregistry.go, which the registry-removal deleted; the dedup-record path still
// needs it.)
func encodeKeyFilename(key fwra.IdempotencyKey) string {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte(key))
	return strings.ToLower(enc)
}

// isNotFound reports whether err is a fwra NotFound (the tolerated
// project.json-not-yet-committed case in ListProjects).
func isNotFound(err error) bool {
	var e *fwra.Error
	return errors.As(err, &e) && e.Kind == fwra.NotFound
}

// isAuth reports whether err is a fwra Auth fault: the credential was rejected or
// has expired (ListProjects fails the whole list when every project refuses it).
func isAuth(err error) bool {
	var e *fwra.Error
	return errors.As(err, &e) && e.Kind == fwra.Auth
}

// encodeProjectDoc serializes the Project aggregate to its on-infrastructure JSON.
// updatedAt is the server-resolved mutation timestamp; the zero time keeps the
// Project's own UpdatedAt (the decoded document's), so a caller that does not stamp
// a fresh time round-trips the committed one.
func encodeProjectDoc(p *Project, updatedAt time.Time) ([]byte, error) {
	if updatedAt.IsZero() {
		updatedAt = p.UpdatedAt
	}
	slots, err := encodeSlotsMap(p)
	if err != nil {
		return nil, err
	}
	doc := projectDoc{
		ID:                   p.ID.String(),
		Version:              int64(p.Version),
		Phase:                int(p.Phase),
		Owner:                string(p.Owner),
		Name:                 p.Name,
		Research:             p.Research,
		OperatingModel:       p.OperatingModel,
		Slots:                slots,
		ActivityGit:          p.ActivityGit,
		ActivityExecution:    p.ActivityExecution,
		ConstructionProgress: p.ConstructionProgress,
		ServiceContracts:     p.ServiceContracts,
		PhaseArtifacts:       p.PhaseArtifacts,
		TestingState:         p.TestingState,
		UpstreamDefects:      p.UpstreamDefects,
		OperatorPaused:       p.OperatorPaused,
		PauseReason:          p.PauseReason,
		ReviewPolicy:         p.ReviewPolicy,
		RuleWaivers:          p.RuleWaivers,
		ModuleDir:            p.ModuleDir,
		WorkspaceRepos:       p.WorkspaceRepos,
		Regenerate:           p.Regenerate,
		UpdatedAt:            updatedAt,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fwra.Wrap(fwra.Infrastructure, err, "projectstate: encode project.json")
	}
	return b, nil
}

// commitMessage embeds the verb + idempotency key in the state commit message.
func commitMessage(op string, key fwra.IdempotencyKey) string {
	return "aiarch: " + op + " " + string(key)
}

// gitadapter.go holds the cred-BINDING adapter + the LOCAL deployment ports + the
// deployment VARIANT CONSTRUCTORS for projectStateAccess — the composition-root policy
// that used to live in cmd/server (buildDesignProjectState + projectstate_git_adapter.go)
// folded into the owning package (step-8 fold).
//
// THE CONTRACT-SHAPE GAP (I-GIT-DESIGN). The git substrate, *GitStore, is cred-threaded:
// every provider-touching verb carries an extra `cred RepoCredential`. The design
// Managers consume the NO-cred ProjectStateAccess
// (CreateProject / ListProjects / Stage / Commit / Reject / Withdraw / AdvancePhase /
// SetResearchInput / ReadProject WITHOUT a cred). The two surfaces cannot be mechanically
// substituted.
//
// RESOLUTION — a cred-BINDING adapter. projectStateGitAdapter presents the Managers'
// existing no-cred ProjectStateAccess and, per call, MINTS the project-scoped
// RepoCredential (via a CredentialMinter port) and injects it into the GitStore verb.
// This keeps the Manager→RA contract honest and places the credential threading EXACTLY
// where architecture.dsl puts it: "the Manager mints the credential via
// getInstallationToken(repo) and threads cred into projectStateAccess."
//
// NO SIDEWAYS EDGE. The CredentialMinter + ProjectCatalog are function/interface PORTS the
// composition root supplies — the projectstate RA NEVER imports or calls sourceControlAccess
// (D-SC §1.1 returned-not-recorded). The LOCAL profile's ports (localCredentialMinter,
// localProjectCatalog, gitRepoLocator) need no GitHub and live HERE; the CLOUD profile's
// sourcecontrol-backed ports stay at the composition root (importing sourcecontrol would be
// a forbidden RA→RA sideways edge) and are passed into NewGitHubProjectStateAccess.

// ---------------------------------------------------------------------------
// VARIANT CONSTRUCTORS — the two live projectStateAccess deployment profiles.
// ---------------------------------------------------------------------------

// NewGitLocalProjectStateAccess builds the LOCAL git projectStateAccess: file:// on-disk
// repos, no credential. The per-project repo URL is taken verbatim (the embedded profile
// drives one throwaway on-disk repo); the catalog is discovered by scanning that repo.
//
// This is the step-8 A2 composegen VARIANT constructor (variant token GitLocal):
// infra-free, so the generated composition root calls it WITHOUT an error return.
// NewGitStore's only error is a nil locator, which is unreachable here (the locator
// is always a constructed non-nil value), so it is panic-guarded as a can't-happen.
func NewGitLocalProjectStateAccess(repoURL string) ProjectStateAccess {
	locator := gitRepoLocator{
		branch:            "main",
		perProjectRepoURL: func(ProjectID) string { return repoURL },
	}
	store, err := NewGitStore(locator, true /* local */)
	if err != nil {
		// Unreachable: locator is a non-nil value. A panic here means the invariant
		// was broken by a code change, not a runtime/config condition.
		panic("projectstate.NewGitLocalProjectStateAccess: " + err.Error())
	}
	// Discover-by-enumeration over the single on-disk project repo (no GitHub
	// installation API in local mode — founder ruling 2026-06-14).
	store = store.WithCatalog(localProjectCatalog{repoURL: repoURL, branch: "main"})
	return &projectStateGitAdapter{store: store, minter: localCredentialMinter{}}
}

// NewGitHubProjectStateAccess builds the CLOUD git projectStateAccess: the per-project
// repos live under the account as <webHost>/<account>/<name>.git, where <name> IS the
// project identity (name-as-identity, C-PA-AD 2026-06-15). The catalog + credential minter
// are sourcecontrol-backed PORTS supplied by the composition root (importing sourcecontrol
// here would be a forbidden RA→RA sideways edge); the installation token is minted in-seam
// through the minter.
func NewGitHubProjectStateAccess(webHost, account string, catalog ProjectCatalog, minter CredentialMinter) (ProjectStateAccess, error) {
	locator := gitRepoLocator{
		branch: "main",
		perProjectRepoURL: func(projectID ProjectID) string {
			return cloudPerProjectRepoURL(webHost, account, projectID.String())
		},
	}
	store, err := NewGitStore(locator, false /* cloud */)
	if err != nil {
		return nil, err
	}
	// Discover-by-enumeration: list the GitHub App installation's aiarch-project repos
	// (founder ruling 2026-06-14 — the registry index repo is removed).
	store = store.WithCatalog(catalog)
	return &projectStateGitAdapter{store: store, minter: minter}, nil
}

// GitActivityStatusPort type-asserts a ProjectStateAccess built by the Git* variants back to
// the git-activity-status port its backing *GitStore serves (the delivery Manager shares the
// design head-state store; status cascade live). ok is false for a non-git
// ProjectStateAccess. This encapsulates the composition root's former private-field
// type-assertion so the adapter stays unexported.
func GitActivityStatusPort(psa ProjectStateAccess) (GitActivityStatusAccess, bool) {
	if a, ok := psa.(*projectStateGitAdapter); ok {
		return a.store, true
	}
	return nil, false
}

// ---------------------------------------------------------------------------
// gitActivityStatusAccess VARIANT CONSTRUCTORS (B6). These are composegen DI entry
// points for the secondary contract promoted off the SAME git substrate as
// projectStateAccess (B2/B3) — each builds its OWN *GitStore via the identical Git*
// projectStateAccess constructor (a second, functionally-equivalent instance addressing
// the same repo; GitStore holds no mutable connection state, so this mirrors the
// composition root's pre-existing "SEPARATE instance, consistent because both address
// the same git repo" pattern, formerly in cmd/server/hooks.go) and narrows it via
// GitActivityStatusPort.
// ---------------------------------------------------------------------------

// NewGitLocalGitActivityStatusAccess builds the LOCAL git gitActivityStatusAccess
// port (composegen variant token GitLocal).
func NewGitLocalGitActivityStatusAccess(repoURL string) GitActivityStatusAccess {
	s, _ := GitActivityStatusPort(NewGitLocalProjectStateAccess(repoURL))
	return s
}

// NewGitHubGitActivityStatusAccess builds the CLOUD git gitActivityStatusAccess
// port (composegen variant token GitHub).
func NewGitHubGitActivityStatusAccess(webHost, account string, catalog ProjectCatalog, minter CredentialMinter) (GitActivityStatusAccess, error) {
	psa, err := NewGitHubProjectStateAccess(webHost, account, catalog, minter)
	if err != nil {
		return nil, err
	}
	s, _ := GitActivityStatusPort(psa)
	return s, nil
}

// cloudPerProjectRepoURL composes the clone URL of a project's per-project repo in the
// CLOUD profile. Under NAME-AS-IDENTITY (C-PA-AD, 2026-06-15) the project identity IS the
// (user-supplied) repo name, so the URL is <webHost>/<account>/<name>.git — the old
// "aiarch-<id>" prefix is DROPPED. This MUST agree with the repo-name the per-project
// credential is scoped to (the credential minter scopes the installation token to
// <account>/<name>.git), so the locator (this URL) and the credential scope address the
// SAME adopted repo verbatim.
func cloudPerProjectRepoURL(webHost, account, name string) string {
	return fmt.Sprintf("%s/%s/%s.git", webHost, account, name)
}

// ---------------------------------------------------------------------------
// CredentialMinter — the port the adapter mints per-call credentials through.
// ---------------------------------------------------------------------------

// CredentialMinter mints the per-project RepoCredential the GitStore's head-state
// writes/reads need. LOCAL returns the no-op local credential; CLOUD mints via the
// sourcecontrol-backed minter the composition root supplies. It is a PORT (not a sibling
// RA the store calls) — no sideways edge.
type CredentialMinter interface {
	// CredentialFor mints the credential a per-project verb runs under.
	CredentialFor(ctx context.Context, projectID ProjectID) (RepoCredential, error)
	// CatalogCredential mints the credential ListProjects runs under (the enumeration +
	// its N+1 per-project head-state reads). CLOUD: an installation-scoped token covering
	// every project repo. LOCAL: the no-op local credential.
	CatalogCredential(ctx context.Context) (RepoCredential, error)
}

// localCredentialMinter is the LOCAL on-disk-git profile: every project repo resolves to
// the trivially-valid local credential, no GitHub.
type localCredentialMinter struct{}

func (localCredentialMinter) CredentialFor(context.Context, ProjectID) (RepoCredential, error) {
	return LocalRepoCredential(), nil
}

func (localCredentialMinter) CatalogCredential(context.Context) (RepoCredential, error) {
	return LocalRepoCredential(), nil
}

// ---------------------------------------------------------------------------
// projectStateGitAdapter — the cred-binding adapter over *GitStore.
// ---------------------------------------------------------------------------

// projectStateGitAdapter binds a CredentialMinter over the cred-threaded *GitStore and
// presents the no-cred ProjectStateAccess the design Managers consume. Each verb mints the
// appropriate-scoped credential just-in-time and injects it: per-project verbs use
// CredentialFor(projectID); the catalog read (ListProjects) uses CatalogCredential.
type projectStateGitAdapter struct {
	store  *GitStore
	minter CredentialMinter
}

var _ ProjectStateAccess = (*projectStateGitAdapter)(nil)

func (a *projectStateGitAdapter) CreateProject(rc fwra.Context, projectID ProjectID, owner OwnerScope, name string) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.CreateProject(ctx, projectID, owner, name, cred, rc.IdempotencyKey)
}

func (a *projectStateGitAdapter) ListProjects(rc fwra.Context, owner OwnerScope) ([]ProjectSummary, error) {
	ctx := rc.Context
	// Discover-by-enumeration: the catalog seam (wired into the GitStore via WithCatalog)
	// enumerates the project repos itself; the per-project head-state reads inside
	// ListProjects mint their own per-project credential through this same minter. Pass the
	// owner's catalog credential (cloud: a token scoped to the installation; local: no-op).
	cred, err := a.catalogCredential(ctx)
	if err != nil {
		return nil, err
	}
	return a.store.ListProjects(ctx, owner, cred)
}

// catalogCredential mints the credential the ListProjects enumeration + its per-project
// head-state reads run under. LOCAL is the no-op local credential. CLOUD mints an
// installation-scoped token (the project-repo reads inside ListProjects share the same
// installation token — the App installation spans every project repo under the account).
func (a *projectStateGitAdapter) catalogCredential(ctx context.Context) (RepoCredential, error) {
	return a.minter.CatalogCredential(ctx)
}

// Compile-time proof the git adapter serves every verb the design-session facet forwards
// to, commit provenance (PM-P2-4) included.
var _ designSessionBase = (*projectStateGitAdapter)(nil)

// CommitArtifactWithProvenance is the provenance-recording Commit (PM-P2-4): the cred is
// minted just-in-time, exactly like the no-cred CommitArtifact, and the acting/rail identity
// threaded from the manager approve→commit path is stamped onto the committed slot.
func (a *projectStateGitAdapter) CommitArtifactWithProvenance(rc fwra.Context, projectID ProjectID, expectedVersion Version, kind ArtifactKind, approvedBy, draftedBy string) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.CommitArtifactWithProvenance(ctx, projectID, expectedVersion, kind, approvedBy, draftedBy, cred, rc.IdempotencyKey)
}

func (a *projectStateGitAdapter) AdvancePhase(rc fwra.Context, projectID ProjectID, expectedVersion Version) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.AdvancePhase(ctx, projectID, expectedVersion, cred, rc.IdempotencyKey)
}

func (a *projectStateGitAdapter) SetResearchInput(rc fwra.Context, projectID ProjectID, expectedVersion Version, research ResearchInput) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.SetResearchInput(ctx, projectID, expectedVersion, research, cred, rc.IdempotencyKey)
}

func (a *projectStateGitAdapter) SetOperatingModel(rc fwra.Context, projectID ProjectID, expectedVersion Version, model OperatingModel) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.SetOperatingModel(ctx, projectID, expectedVersion, model, cred, rc.IdempotencyKey)
}

func (a *projectStateGitAdapter) ReadProject(rc fwra.Context, projectID ProjectID) (Project, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return Project{}, err
	}
	return a.store.ReadProject(rc, projectID, cred)
}

// ReadProjectVersion serves the cheap version-only read over the git substrate. The git
// head-state read still hydrates the whole project.json blob, but the verb keeps the
// Manager↔RA contract honest: the Temporal Activity returns only the uint64 Version across
// the boundary. Absence stays fwra.NotFound via the underlying ReadProject.
func (a *projectStateGitAdapter) ReadProjectVersion(rc fwra.Context, projectID ProjectID) (Version, error) {
	p, err := a.ReadProject(rc, projectID)
	if err != nil {
		return 0, err
	}
	return p.Version, nil
}

// ReadProjectOnBranch is the branch-aware read-back (I-DESIGN-DISPATCH §2a). An empty
// branch reads the default/main exactly as ReadProject; a non-empty branch reads the
// not-yet-merged draft on the session branch. The cred is minted just-in-time.
func (a *projectStateGitAdapter) ReadProjectOnBranch(rc fwra.Context, projectID ProjectID, branch string) (Project, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return Project{}, err
	}
	return a.store.ReadProjectOnBranch(ctx, projectID, branch, cred)
}

// StageArtifactForReviewOnBranch is the branch-aware AwaitingReview thin-write
// (I-DESIGN-DISPATCH §2a): an empty branch behaves exactly as StageArtifactForReview
// (main); a non-empty branch lands the staged-slot status flip on the session branch the
// draft lives on.
func (a *projectStateGitAdapter) StageArtifactForReviewOnBranch(rc fwra.Context, projectID ProjectID, expectedVersion Version, branch string, model ArtifactModel, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.StageArtifactForReviewOnBranch(ctx, projectID, expectedVersion, branch, model, cred, idempotencyKey)
}

// SeedReviewCommentsOnBranch is the F38 amendment ledger-seed (append open comments, no
// status change). The cred is minted just-in-time, exactly like the other ledger verbs.
func (a *projectStateGitAdapter) SeedReviewCommentsOnBranch(rc fwra.Context, projectID ProjectID, expectedVersion Version, branch string, kind ArtifactKind, round int64, comments []ReviewComment, replies []ReviewReply, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.SeedReviewCommentsOnBranch(ctx, projectID, expectedVersion, branch, kind, round, comments, replies, cred, idempotencyKey)
}

// RecordOperatorPaused records the operator-paused head-state transition: OperatorPaused
// true and PauseReason set. One of the three PROJECT-SCOPED records that moved here from the
// deleted constructionTransitionAccess (dct Plan 4 Task 3); like every op on this facet it
// takes no credential — the cred is minted just-in-time.
func (a *projectStateGitAdapter) RecordOperatorPaused(rc fwra.Context, projectID ProjectID, expectedVersion Version, reason string, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.recordOperatorPaused(rc, projectID, expectedVersion, reason, cred, idempotencyKey)
}

// RecordSdpReviewOutcome records an M0 reject-all or grace-window revoke (see
// GitStore.recordSdpReviewOutcome). The cred is minted just-in-time.
func (a *projectStateGitAdapter) RecordSdpReviewOutcome(rc fwra.Context, projectID ProjectID, expectedVersion Version, outcome ArtifactReviewStatus, feedback string, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	cred, err := a.minter.CredentialFor(rc.Context, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.recordSdpReviewOutcome(rc, projectID, expectedVersion, outcome, feedback, cred, idempotencyKey)
}

// RecordTrackingPoint records one week's tracking point (see
// GitStore.recordTrackingPoint). The cred is minted just-in-time.
func (a *projectStateGitAdapter) RecordTrackingPoint(rc fwra.Context, projectID ProjectID, expectedVersion Version, point EvPoint, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	cred, err := a.minter.CredentialFor(rc.Context, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.recordTrackingPoint(rc, projectID, expectedVersion, point, cred, idempotencyKey)
}

// RecordOperatorResumed clears the recorded pause (plan B1.7). The cred is minted
// just-in-time.
func (a *projectStateGitAdapter) RecordOperatorResumed(rc fwra.Context, projectID ProjectID, expectedVersion Version, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.recordOperatorResumed(rc, projectID, expectedVersion, cred, idempotencyKey)
}

// RecordReviewPolicy persists the per-project ReviewPolicy. The cred is minted
// just-in-time.
func (a *projectStateGitAdapter) RecordReviewPolicy(rc fwra.Context, projectID ProjectID, expectedVersion Version, policy ReviewPolicy, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.recordReviewPolicy(rc, projectID, expectedVersion, policy, cred, idempotencyKey)
}

// AcknowledgeStaleBasis clears a committed slot's StaleBasis + records the reviewer's
// "reviewed — unaffected" audit entry on main (F45). The cred is minted just-in-time.
func (a *projectStateGitAdapter) AcknowledgeStaleBasis(rc fwra.Context, projectID ProjectID, expectedVersion Version, kind ArtifactKind, note string, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.AcknowledgeStaleBasis(ctx, projectID, expectedVersion, kind, note, cred, idempotencyKey)
}

// ReconcileBranchFromMain is the branch-reconcile verb (F80c): it overlays main's slots
// (bar the ones the branch is drafting) onto the activity-branch tip so a diverged PR becomes
// mergeable. `kinds` is the PRESERVE set — see the store method. The cred is minted
// just-in-time.
func (a *projectStateGitAdapter) ReconcileBranchFromMain(rc fwra.Context, projectID ProjectID, expectedVersion Version, branch string, kinds []ArtifactKind, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	ctx := rc.Context
	cred, err := a.minter.CredentialFor(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return a.store.ReconcileBranchFromMain(ctx, projectID, expectedVersion, branch, kinds, cred, idempotencyKey)
}

// ---------------------------------------------------------------------------
// RepoLocator — resolves a projectID to a per-project git store handle. It is the seam
// where the deployment profile supplies the concrete URL scheme
// (github.com/<account>/<name>.git in cloud — name-as-identity, C-PA-AD; a file:// path in
// LOCAL). A plain function-backed value, NOT a sibling RA — no sideways edge.
// ---------------------------------------------------------------------------

// gitRepoLocator builds *fwgithub.GitStore handles for per-project repos.
// perProjectRepoURL maps a projectID to its clone URL. The cross-project registry repo is
// GONE (founder ruling 2026-06-14): the catalog is discovered by enumeration.
type gitRepoLocator struct {
	branch            string
	perProjectRepoURL func(projectID ProjectID) string
}

func (l gitRepoLocator) ProjectRepo(projectID ProjectID) (*fwgithub.GitStore, error) {
	url := l.perProjectRepoURL(projectID)
	if url == "" {
		return nil, fwra.New(fwra.ContractMisuse, fmt.Sprintf("gitRepoLocator: empty repo URL for project %s", projectID))
	}
	return fwgithub.NewGitStore(url, l.branch)
}

// WriteQueueKey satisfies repoQueueKeyer: the canonical repo URL + the CAS target branch
// (the locator's default when branch is empty, "main" when that is empty too, exactly as
// fwgithub.NewGitStore resolves it), so every facet's store over one repo shares a queue.
func (l gitRepoLocator) WriteQueueKey(projectID ProjectID, branch string) string {
	url := l.perProjectRepoURL(projectID)
	if url == "" {
		return ""
	}
	if branch == "" {
		branch = l.branch
	}
	if strings.TrimSpace(branch) == "" {
		branch = "main"
	}
	return canonicalRepoKey(url) + "@" + branch
}

// DescribeRepo satisfies repoDescriber: exposes the resolved repo's clone URL /
// local path for diagnostics (the project-identity guard's error text). In the
// LOCAL profile this is the ONE fixed on-disk repo every projectID resolves to
// (perProjectRepoURL ignores its argument there) — exactly the identifier a human
// needs to find the corrupted repo after a cross-project write was refused.
func (l gitRepoLocator) DescribeRepo(projectID ProjectID) string {
	return l.perProjectRepoURL(projectID)
}

// ProjectRepoOnBranch satisfies BranchRepoLocator (I-DESIGN-DISPATCH §2a): it binds the
// per-project GitStore handle to a CALLER-SUPPLIED branch instead of the locator's default.
// The design Managers thread the SESSION BRANCH here so the read-back + the AwaitingReview
// thin-write ride over the branch the Action committed the draft on; after merge they pass
// "" (the default ProjectRepo, main).
func (l gitRepoLocator) ProjectRepoOnBranch(projectID ProjectID, branch string) (*fwgithub.GitStore, error) {
	if branch == "" {
		return l.ProjectRepo(projectID)
	}
	url := l.perProjectRepoURL(projectID)
	if url == "" {
		return nil, fwra.New(fwra.ContractMisuse, fmt.Sprintf("gitRepoLocator: empty repo URL for project %s", projectID))
	}
	return fwgithub.NewGitStore(url, branch)
}

// ---------------------------------------------------------------------------
// ProjectCatalog — the discover-by-enumeration seam ListProjects consumes. The LOCAL
// profile's catalog needs no GitHub and lives here; the CLOUD catalog is a
// sourcecontrol-backed port supplied by the composition root.
// ---------------------------------------------------------------------------

// localProjectCatalog enumerates the LOCAL on-disk-git profile's project repos. In the
// local/embedded profile there is no GitHub installation API; the local substrate is a
// single fixed per-project repo URL (the embedded profile drives ONE project at a time
// through the wedge). The catalog reads the one known repo's project.json head and yields
// its id+title if present. scanRepoURL is the file:// URL of that repo.
type localProjectCatalog struct {
	repoURL string
	branch  string
}

func (c localProjectCatalog) ListProjectRepos(ctx context.Context, _ OwnerScope, cred RepoCredential) ([]ProjectCatalogRef, error) {
	if c.repoURL == "" {
		return nil, nil
	}
	store, err := fwgithub.NewGitStore(c.repoURL, c.branch)
	if err != nil {
		return nil, err
	}
	snap, err := store.ReadSubtree(ctx, ".aiarch/state", fwgithub.GitAuth{Local: true})
	if err != nil {
		return nil, err
	}
	raw, ok := snap.Files["project.json"]
	if !ok {
		return nil, nil // repo exists but no project committed yet — empty catalog
	}
	var doc struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if jerr := json.Unmarshal(raw, &doc); jerr != nil {
		return nil, jerr
	}
	if doc.ID == "" {
		return nil, nil // committed project.json with no id — nothing to surface
	}
	_ = cred
	// NAME-AS-IDENTITY (C-PM-Δ): the stored id IS the project identity (the repo name),
	// carried verbatim — no uuid.Parse.
	return []ProjectCatalogRef{{ProjectID: ProjectID(doc.ID), Title: doc.Name}}, nil
}

// PhaseArtifactPayload is a tagged union of all phase artifact types.
// Exactly one field should be set. ApplyPhaseArtifactPayload inspects which
// field is non-zero and routes it to the right map in PhaseArtifacts or
// TestingState. mapKey is the component/surface/resource/doc name used as the
// map key for PhaseArtifacts fields; it is unused for pointer-scalar TestingState
// fields (HarnessModule, PerfHarness, QualityAuditReport).
// Convention: exactly one field per call. This is NOT enforced at runtime (multiple
// set fields will route all of them). A typed sum type would enforce the invariant,
// which now may be feasible since cs.Type/cs.Variant are populated by seed-construction.
type PhaseArtifactPayload struct {
	// PhaseArtifacts fields (keyed by mapKey)
	SRS              *SRSRecord
	TestPlan         *TestPlanRecord
	IntegrationNote  *IntegrationNoteRecord
	UXRequirements   *UXRequirementsRecord
	UIDesign         *UIDesignRecord
	ProvisioningSpec *ProvisioningSpecRecord
	DeployNote       *DeployNoteRecord
	DocOutline       *DocOutlineRecord
	DocNote          *DocNoteRecord
	// AcceptancePlan is the project's one acceptance plan (Amendment C). It belongs to no
	// component, so it is no map entry and the mapKey does not apply: it is always filed as
	// .phaseArtifacts.acceptancePlan (the record verb forces the key acceptance). It is a fill of
	// the acceptance form, the same record a contract's plan is.
	AcceptancePlan *TestPlanRecord
	// TestingState fields (project-level singletons / slices). CheckRun REPLACES a
	// recorded run with the same ID (the venue re-records a run it re-ran) and appends
	// otherwise.
	HarnessModule *HarnessModule
	PerfHarness   *PerfHarness
	QualityGate   *QualityGate
	CheckRun      *CheckRun
	PlanDefect    *PlanDefectReport
	Defect        *DefectRecord
	// QualityAuditReport replaces the string in TestingState when non-empty.
	QualityAuditReport string
}

// stampExit writes the one terminal head fact an exit leaves: the completion clock, once.
// WRITE-ONCE because the FIRST terminal is the true one — a later record must not re-date
// an activity that already finished (the rule RecordActivityOutcome states and OpenActivity
// leans on when it refuses to resurrect a terminal row).
func stampExit(cs *ActivityExecution, now time.Time) {
	if cs.CompletedAt == nil {
		t := now
		cs.CompletedAt = &t
	}
}

// validateOperatorNoteInput is RecordOperatorNote's ContractMisuse gate.
func validateOperatorNoteInput(activityID string, note OperatorNoteInput) error {
	switch {
	case activityID == "":
		return fwra.New(fwra.ContractMisuse, "projectstate.RecordOperatorNote: empty activityID")
	case note.NoteID == "":
		return fwra.New(fwra.ContractMisuse, "projectstate.RecordOperatorNote: empty noteId")
	case strings.TrimSpace(note.Text) == "":
		return fwra.New(fwra.ContractMisuse, "projectstate.RecordOperatorNote: blank note text")
	}
	switch note.Kind {
	case NoteSendBack, NoteRetry, NoteTakeover, NoteReassign, NoteSkip, NoteRequeue:
		return nil
	case OperatorNoteKindUnknown:
		return fwra.New(fwra.ContractMisuse, "projectstate.RecordOperatorNote: unknown note kind 0")
	}
	return fwra.New(fwra.ContractMisuse, fmt.Sprintf("projectstate.RecordOperatorNote: unknown note kind %d", int(note.Kind)))
}

// sameOperatorNote reports whether a recorded note carries exactly the input's content
// (RecordedAt and the delivery stamp are the store's, not the caller's).
func sameOperatorNote(n OperatorNote, in OperatorNoteInput) bool {
	return n.Kind == in.Kind && n.Gate == in.Gate && n.Text == in.Text && slices.Equal(n.Comments, in.Comments)
}

// recordOperatorPaused records the operator-paused head-state transition by
// setting Project.OperatorPaused = true and Project.PauseReason = reason.
func (s *GitStore) recordOperatorPaused(rc fwra.Context, projectID ProjectID, expectedVersion Version, reason string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	return s.applyMutation(rc.Context, "RecordOperatorPaused", projectID, expectedVersion, fp(pauseFootprint), cred, idempotencyKey, modeRequireExisting, func(p *Project) error {
		p.OperatorPaused = true
		p.PauseReason = reason
		return nil
	})
}

// recordSdpReviewOutcome records the M0 gate's two NON-commit outcomes on the SDP review
// slot (use case commit-to-a-project-option; DCT §12 B7 — the use case stands):
//
//   - ReviewRejected (reject-all + feedback): no presented option is acceptable; the slot
//     reads rejected with the feedback on its review thread, and the project stays in (or
//     returns to) project design for a fresh set of options. Feedback is required.
//   - ReviewWithdrawn (the grace-window revoke): a COMMITTED option is withdrawn; the slot
//     reads withdrawn and the project returns to project design to await a new decision
//     (construction rows already opened stay as history; the pump's M0 fence holds them).
//
// A commit is NOT recorded here — it is CommitArtifactWithProvenance + AdvancePhase. Any
// other outcome, a reject without feedback, a reject of an SDP review not awaiting review,
// and a revoke of one not committed are ContractMisuse. Whether a revoke is still inside
// its grace window is the Manager's policy, not this store's.
func (s *GitStore) recordSdpReviewOutcome(rc fwra.Context, projectID ProjectID, expectedVersion Version, outcome ArtifactReviewStatus, feedback string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	const verb = "projectstate.RecordSdpReviewOutcome"
	switch outcome {
	case ReviewRejected:
		if strings.TrimSpace(feedback) == "" {
			return 0, fwra.New(fwra.ContractMisuse, verb+": a reject-all carries the architect's feedback; got none")
		}
	case ReviewWithdrawn:
	case ReviewNone, ReviewAwaitingReview, ReviewCommitted:
		return 0, fwra.New(fwra.ContractMisuse, fmt.Sprintf("%s: outcome %d is not an M0 outcome this verb records (rejected or withdrawn; a commit is CommitArtifactWithProvenance)", verb, int(outcome)))
	default:
		return 0, fwra.New(fwra.ContractMisuse, fmt.Sprintf("%s: unknown outcome %d", verb, int(outcome)))
	}
	return s.applyMutation(rc.Context, "RecordSdpReviewOutcome", projectID, expectedVersion, slotFootprint(KindSdpReview), cred, idempotencyKey, modeRequireExisting, func(p *Project) error {
		slot, ok := slotPtr(p, KindSdpReview)
		if !ok {
			return fwra.New(fwra.ContractMisuse, verb+": the project has no SDP review slot")
		}
		switch outcome {
		case ReviewRejected:
			if slot.Status != ReviewAwaitingReview {
				return fwra.New(fwra.ContractMisuse, fmt.Sprintf("%s: reject-all needs an SDP review awaiting review; it is %d", verb, int(slot.Status)))
			}
		case ReviewWithdrawn:
			if slot.Status != ReviewCommitted {
				return fwra.New(fwra.ContractMisuse, fmt.Sprintf("%s: only a committed SDP review can be revoked; it is %d", verb, int(slot.Status)))
			}
		case ReviewNone, ReviewAwaitingReview, ReviewCommitted:
			// refused above
		}
		slot.Status = outcome
		p.Phase = PhaseProjectDesign
		if strings.TrimSpace(feedback) != "" {
			round := max(slot.Revisions, 1)
			slot.ReviewThread = appendReviewComments(slot.ReviewThread, round, []ReviewComment{{
				Text: feedback, AuthorRole: gateReviewerRole, Type: ReviewCommentTypeChangeRequest,
			}})
		}
		return nil
	})
}

// gateReviewerRole is the author of an M0 gate's feedback: the human at the gate. It is
// not an agent role (isReviewerRole), so the feedback reads as the reviewer's.
const gateReviewerRole = "operator"

// recordTrackingPoint records one week's point on the durable construction progress
// record (use case track-weekly-project-progress, Righting Software Appendix A): the
// earned-value and planned-value percentages of that week, and its note — "no trend"
// before four points exist, or the corrective-action / replan-trigger note. One point per
// week: re-recording a week (the corrective note recorded after the point) replaces it;
// points stay in week order. A week below 1, or a project with no construction progress
// record (not in construction), is ContractMisuse.
func (s *GitStore) recordTrackingPoint(rc fwra.Context, projectID ProjectID, expectedVersion Version, point EvPoint, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	const verb = "projectstate.RecordTrackingPoint"
	if point.Week < 1 {
		return 0, fwra.New(fwra.ContractMisuse, fmt.Sprintf("%s: week %d; tracking weeks start at 1", verb, point.Week))
	}
	return s.applyMutation(rc.Context, "RecordTrackingPoint", projectID, expectedVersion, fp(trackingFootprint), cred, idempotencyKey, modeRequireExisting, func(p *Project) error {
		if p.ConstructionProgress == nil {
			return fwra.New(fwra.ContractMisuse, verb+": the project has no construction progress record; it is not in construction")
		}
		pts := p.ConstructionProgress.Points
		i := sort.Search(len(pts), func(i int) bool { return pts[i].Week >= point.Week })
		if i < len(pts) && pts[i].Week == point.Week {
			pts[i] = point
		} else {
			pts = slices.Insert(pts, i, point)
		}
		p.ConstructionProgress.Points = pts
		return nil
	})
}

// recordOperatorResumed records the operator-resumed head-state transition (plan B1.7):
// it clears Project.OperatorPaused and Project.PauseReason, so the project reads — and
// encodes, both fields being omitempty — exactly as one that was never paused. Resuming a
// project that is not paused changes no field: the construction Manager's façade owns the
// "not paused" precondition, so the RA stays an idempotent writer of the cleared state.
func (s *GitStore) recordOperatorResumed(rc fwra.Context, projectID ProjectID, expectedVersion Version, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	return s.applyMutation(rc.Context, "RecordOperatorResumed", projectID, expectedVersion, fp(pauseFootprint), cred, idempotencyKey, modeRequireExisting, func(p *Project) error {
		p.OperatorPaused = false
		p.PauseReason = ""
		return nil
	})
}

// recordReviewPolicy persists the per-project ReviewPolicy by setting
// Project.ReviewPolicy = policy.
func (s *GitStore) recordReviewPolicy(rc fwra.Context, projectID ProjectID, expectedVersion Version, policy ReviewPolicy, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	return s.applyMutation(rc.Context, "RecordReviewPolicy", projectID, expectedVersion, fp(reviewPolicyFootprint), cred, idempotencyKey, modeRequireExisting, func(p *Project) error {
		p.ReviewPolicy = policy
		return nil
	})
}

// ApplyPhaseArtifactPayload routes a phase-artifact / testing-state payload into the
// Project aggregate, exported so the aiarch-state MCP construction verbs
// (cmd/aiarch-state-mcp) reuse the SAME routing as the server. One source of truth for
// which payload field lands in which PhaseArtifacts / TestingState slot; the caller
// validates the mutated aggregate through the codec + methodcheck exactly as the server
// does.
func ApplyPhaseArtifactPayload(p *Project, mapKey string, payload PhaseArtifactPayload) {
	applyPhaseArtifactPayload(p, mapKey, payload)
}

// applyPhaseArtifactPayload routes the payload to the correct Project field.
// It is a pure function (no I/O) extracted for testability.
func applyPhaseArtifactPayload(p *Project, mapKey string, payload PhaseArtifactPayload) {
	applyPhaseArtifactsPayload(p, mapKey, payload)
	applyTestingStatePayload(p, payload)
}

// applyPhaseArtifactsPayload routes the PhaseArtifacts-group fields (keyed by
// mapKey) from the payload into p.PhaseArtifacts, lazy-allocating as needed. Each
// field is one putPhaseRecord: a nil payload field leaves its map untouched.
func applyPhaseArtifactsPayload(p *Project, mapKey string, payload PhaseArtifactPayload) {
	putPhaseRecord(p, func(pa *PhaseArtifacts) *map[string]SRSRecord { return &pa.SRS }, mapKey, payload.SRS)
	putPhaseRecord(p, func(pa *PhaseArtifacts) *map[string]TestPlanRecord { return &pa.TestPlan }, mapKey, payload.TestPlan)
	putPhaseRecord(p, func(pa *PhaseArtifacts) *map[string]IntegrationNoteRecord { return &pa.IntegrationNote }, mapKey, payload.IntegrationNote)
	putPhaseRecord(p, func(pa *PhaseArtifacts) *map[string]UXRequirementsRecord { return &pa.UXRequirements }, mapKey, payload.UXRequirements)
	putPhaseRecord(p, func(pa *PhaseArtifacts) *map[string]UIDesignRecord { return &pa.UIDesign }, mapKey, payload.UIDesign)
	putPhaseRecord(p, func(pa *PhaseArtifacts) *map[string]ProvisioningSpecRecord { return &pa.ProvisioningSpec }, mapKey, payload.ProvisioningSpec)
	putPhaseRecord(p, func(pa *PhaseArtifacts) *map[string]DeployNoteRecord { return &pa.DeployNote }, mapKey, payload.DeployNote)
	putPhaseRecord(p, func(pa *PhaseArtifacts) *map[string]DocOutlineRecord { return &pa.DocOutline }, mapKey, payload.DocOutline)
	putPhaseRecord(p, func(pa *PhaseArtifacts) *map[string]DocNoteRecord { return &pa.DocNote }, mapKey, payload.DocNote)
	if payload.AcceptancePlan != nil {
		ensurePhaseArtifacts(p).AcceptancePlan = payload.AcceptancePlan
	}
}

// ensurePhaseArtifacts lazy-inits p.PhaseArtifacts and returns it.
func ensurePhaseArtifacts(p *Project) *PhaseArtifacts {
	if p.PhaseArtifacts == nil {
		p.PhaseArtifacts = &PhaseArtifacts{}
	}
	return p.PhaseArtifacts
}

// putPhaseRecord stores rec under mapKey in the PhaseArtifacts map field selects,
// lazy-allocating PhaseArtifacts and the map. A nil rec is a no-op (the payload did
// not carry that artifact).
func putPhaseRecord[T any](p *Project, field func(*PhaseArtifacts) *map[string]T, mapKey string, rec *T) {
	if rec == nil {
		return
	}
	m := field(ensurePhaseArtifacts(p))
	if *m == nil {
		*m = make(map[string]T)
	}
	(*m)[mapKey] = *rec
}

// applyTestingStatePayload routes the TestingState-group fields (project-level
// singletons and append-slices) from the payload into p.TestingState,
// lazy-allocating as needed.
func applyTestingStatePayload(p *Project, payload PhaseArtifactPayload) {
	ensureTestingState := func() *TestingState {
		if p.TestingState == nil {
			p.TestingState = &TestingState{}
		}
		return p.TestingState
	}
	if payload.HarnessModule != nil {
		ensureTestingState().HarnessModule = payload.HarnessModule
	}
	if payload.PerfHarness != nil {
		ensureTestingState().PerfHarness = payload.PerfHarness
	}
	if payload.QualityGate != nil {
		ts := ensureTestingState()
		ts.QualityGates = append(ts.QualityGates, *payload.QualityGate)
	}
	if payload.CheckRun != nil {
		ts := ensureTestingState()
		replaced := false
		for i := range ts.CheckRuns {
			if ts.CheckRuns[i].ID == payload.CheckRun.ID {
				ts.CheckRuns[i] = *payload.CheckRun
				replaced = true
			}
		}
		if !replaced {
			ts.CheckRuns = append(ts.CheckRuns, *payload.CheckRun)
		}
	}
	if payload.PlanDefect != nil {
		ts := ensureTestingState()
		i := slices.IndexFunc(ts.PlanDefects, func(r PlanDefectReport) bool { return r.ID == payload.PlanDefect.ID })
		if i >= 0 {
			ts.PlanDefects[i] = *payload.PlanDefect
		} else {
			ts.PlanDefects = append(ts.PlanDefects, *payload.PlanDefect)
		}
	}
	if payload.Defect != nil {
		ts := ensureTestingState()
		ts.Defects = append(ts.Defects, *payload.Defect)
	}
	if payload.QualityAuditReport != "" {
		ensureTestingState().QualityAuditReport = payload.QualityAuditReport
	}
}

// String returns the canonical name for the outcome.
func (o ActivityOutcome) String() string {
	switch o {
	case ActivityOutcomeCompleted:
		return "Completed"
	case ActivityOutcomeSkipped:
		return "Skipped"
	case ActivityOutcomeTakenOver:
		return "TakenOver"
	case ActivityOutcomeUnknown:
		return "Unknown"
	}
	// Unreachable for the four defined ActivityOutcome values above (the exhaustive
	// linter enforces that every real variant has its own case); kept as a defensive
	// fallback for an out-of-range ordinal.
	return "Unknown"
}

// reconcile.go holds the DETERMINISTIC project.json reconciliation the design rail uses
// when a session branch has diverged from main (F80).
//
// A design session branch is AwaitingReview while main can keep advancing (staleness
// acknowledgements, question seeds, a sibling artifact committing) — every one of those
// touches the SAME single file, .aiarch/state/project.json. A plain `git merge` of main
// into the session branch then conflicts on that file, which today dead-ends the
// redraft/answer refresh job (a RED merge-conflict) and leaves the PR mergeable_state=
// dirty so the approve-time merge cannot complete.
//
// The resolution is deterministic because project.json is a SERVER-OWNED,
// SINGLE-WRITER-PER-SLOT document: a design session legitimately owns exactly ONE slot —
// the artifact kind it is authoring — and never writes any other slot. So the reconciled
// document is unambiguously main's document (which carries every OTHER slot's latest
// committed content) with the session's OWN slot overlaid from the session-branch
// document. No content is guessed and no human merge is needed.

// ReconcileSlotOntoBase returns the reconciled project.json for a diverged design session
// branch: the `base` document (main's latest project.json) with the session's OWN slot —
// the one named by `kind` — overlaid from the `ours` document (the session-branch
// project.json). It is the single deterministic resolver shared by the workflow refresh
// step (via the aiarch-state-mcp `reconcile` subcommand) and the approve-time merge
// window (via the server's branch-reconcile activity), so both paths reconcile
// identically.
//
// The overlay is the WHOLE ArtifactSlot for `kind` (status, model, notes, the PM-critique
// carrier, the durable review thread, revisions, staleBasis): the session branch is the
// authoritative home of the in-flight draft AND its review ledger, so its slot wins
// wholesale, while every other slot comes from `base` (which may have advanced). Both
// documents are decoded and the result re-encoded through the SAME strict server codec,
// so a reconciled document is byte-for-byte what the server accepts on read-back (and it
// re-runs the F81 required-field gate over both inputs).
func ReconcileSlotOntoBase(base, ours []byte, projectID ProjectID, kind ArtifactKind) ([]byte, error) {
	baseProj, ok, err := DecodeProjectJSON(base, projectID)
	if err != nil {
		return nil, fmt.Errorf("reconcile: decode base (main) project state: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("reconcile: base (main) carried no project document")
	}
	ourProj, ok, err := DecodeProjectJSON(ours, projectID)
	if err != nil {
		return nil, fmt.Errorf("reconcile: decode session-branch project state: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("reconcile: session branch carried no project document")
	}

	baseSlot, ok := slotPtr(&baseProj, kind)
	if !ok {
		return nil, fmt.Errorf("reconcile: no slot for artifact kind %s", kind)
	}
	ourSlot, ok := slotPtr(&ourProj, kind)
	if !ok {
		return nil, fmt.Errorf("reconcile: no slot for artifact kind %s", kind)
	}
	// Overlay the session's OWN slot onto main's document. Every other slot is left as
	// main has it (the whole point: pick up main's concurrent advances), and this slot
	// takes the session-branch value wholesale (the in-flight draft + its review ledger).
	*baseSlot = *ourSlot

	return EncodeProjectJSON(baseProj)
}

// OverlaySlotFromBranchOntoMain is the in-memory twin of ReconcileSlotOntoBase for the
// server's branch-reconcile activity, which already holds decoded Projects (read via
// ReadProject / ReadProjectOnBranch) rather than raw bytes. It mutates `mainProj` in
// place, overlaying the session's OWN slot (kind) from `branchProj`, so the caller can
// commit the reconciled aggregate to the branch tip through the normal branch write path.
func OverlaySlotFromBranchOntoMain(mainProj *Project, branchProj *Project, kind ArtifactKind) error {
	mainSlot, ok := slotPtr(mainProj, kind)
	if !ok {
		return fmt.Errorf("reconcile: no slot for artifact kind %s", kind)
	}
	branchSlot, ok := slotPtr(branchProj, kind)
	if !ok {
		return fmt.Errorf("reconcile: no slot for artifact kind %s", kind)
	}
	*mainSlot = *branchSlot
	return nil
}

// Provenance is the ADDITIVE commit-provenance record for a committed artifact
// slot (PM-P2-4). It records WHO committed and WHEN, captured at the rail's approve→commit
// transition, so the read model can render "committed <date> · approved by X · drafted by Y"
// under the committed strip.
//
// It follows the staleBasisCause pattern (a19a25b + a9867cf) exactly:
//   - omitempty everywhere: an uncommitted slot carries no provenance, and every field is
//     independently optional so a commit with no acting identity still records committedAt.
//   - NO back-fill: a slot committed BEFORE this field existed reads back with a nil
//     Provenance. Absent provenance is allowed — the read model simply omits the line.
//   - The record is refreshed on every commit (a re-commit / amendment restamps it with the
//     new commit's committedAt + acting identity).
type Provenance struct {
	// CommittedAt is the RFC3339 wall-clock instant the commit landed, server-resolved from
	// the store's clock at commit time (RA code, time.Now() is fine). Always present on a
	// provenance-recorded commit.
	CommittedAt string `json:"committedAt,omitempty"`
	// ApprovedBy is a human-facing label for the acting identity that approved the commit
	// (the reviewer's username / email / subject, derived from the caller's security.Principal
	// at the manager boundary and threaded down). Empty when no identity reached the commit
	// path (e.g. a dev-mode zero principal) — absence is allowed.
	ApprovedBy string `json:"approvedBy,omitempty"`
	// DraftedBy is a human-facing label for the drafting agent/rail that produced the draft
	// (v1: the agentic design rail identity, plus the amendment-session marker when known).
	// Empty on a substrate that records no rail identity.
	DraftedBy string `json:"draftedBy,omitempty"`
}

// AllArtifactKinds returns every defined ArtifactKind in the stable slot order
// (Phase 1 then Phase 2). This is the single enumeration of the closed set —
// used by codecs and the coverage test to ensure a new kind added to the iota
// block is also covered by NewModelForKind.
func AllArtifactKinds() []ArtifactKind {
	return []ArtifactKind{
		// Phase 1
		KindMission,
		KindGlossary,
		KindScrubbedRequirements,
		KindVolatilities,
		KindCoreUseCases,
		KindSystem,
		KindOperationalConcepts,
		KindStandardCheck,
		// Phase 2
		KindPlanningAssumptions,
		KindActivityList,
		KindNetwork,
		KindNormalSolution,
		KindSubcriticalSolution,
		KindCompressedSolution,
		KindDecompressedSolution,
		KindRiskModel,
		KindSdpReview,
	}
}

// NewModelForKind returns a freshly-allocated zero-value concrete pointer that
// implements ArtifactModel for kind, suitable for JSON unmarshalling into. For
// the four Solution slot kinds (KindNormalSolution, KindSubcriticalSolution,
// KindCompressedSolution, KindDecompressedSolution) the returned *Solution has
// SlotKind pre-set to kind so the slot identity is preserved across a codec
// round-trip even if the persisted JSON omits the field.
//
// Returns (nil, false) for any kind not in AllArtifactKinds().
// This is the canonical factory: both the Temporal payload codec and the JSONB
// codec delegate here so a new ArtifactKind missed from this switch is caught
// by TestNewModelForKindCoversAllKinds rather than silently crashing at runtime.
func NewModelForKind(kind ArtifactKind) (ArtifactModel, bool) {
	switch kind {
	case KindMission:
		return &MissionStatement{}, true
	case KindGlossary:
		return &Glossary{}, true
	case KindScrubbedRequirements:
		return &ScrubbedRequirements{}, true
	case KindVolatilities:
		return &Volatilities{}, true
	case KindCoreUseCases:
		return &CoreUseCases{}, true
	case KindSystem:
		return &System{}, true
	case KindOperationalConcepts:
		return &DeploymentOperationsModel{}, true
	case KindStandardCheck:
		return &StandardCheck{}, true
	case KindPlanningAssumptions:
		return &PlanningAssumptions{}, true
	case KindActivityList:
		return &ActivityList{}, true
	case KindNetwork:
		return &Network{}, true
	case KindNormalSolution,
		KindSubcriticalSolution,
		KindCompressedSolution,
		KindDecompressedSolution:
		return &Solution{SlotKind: kind}, true
	case KindRiskModel:
		return &RiskModel{}, true
	case KindSdpReview:
		return &SdpReview{}, true
	default:
		return nil, false
	}
}

// ProjectID is the project aggregate identifier — NAME-AS-IDENTITY: a string
// DEFINED type whose value IS the user-supplied adopted repo name (project name ==
// repo name, server-resolved), threaded verbatim through adopt → seat →
// createProject and round-tripped as the persisted `.aiarch/state/` `id`. The
// empty string is the zero value (the "no project" sentinel). The git catalog
// enumerates by the `aiarch-project` topic and returns repo name == this identity
// (sourceControlAccess.md §10.1 Q7 — re-derivation degenerates to identity, so no
// head-state repo-ref column).

// String returns the project identity as a plain string.
func (p ProjectID) String() string { return string(p) }

// Version is the optimistic-concurrency token: per-aggregate mutation count.
// 0 == no row yet. Bumped by one on each successful write verb. NOT a row id or
// timestamp. (projectStateAccess.md §3.0)

// OwnerScope identifies the owning principal of a project (e.g. the subject or
// email of the authenticated user). It scopes the project catalog so ListProjects
// returns only the rows a principal owns. A plain string newtype — the RA stores
// it verbatim and never interprets it. (Task 2.3)

// ComponentID is the stable identifier for a System component.
//
// NAME-AS-IDENTITY (founder decision 2026-06-04): a Component's identity is its
// human-readable Name, carried as a JSONPath/React-key-safe SLUG string. The
// server assigns ComponentID = Slug(Component.Name) in the LLM-draft finalize
// pass (systemdesign.finalize*); the LLM never emits an id. Cross-references
// (Relationship.From/To, a DynamicView step's call endpoints,
// DeployContainer.Components) carry this same slug. It is a plain string
// alias — validators use it as an opaque map key and format it directly; the
// persisted/served `id` field and the webApp JSONPath anchors ($.components[id=…])
// are unchanged in SHAPE (still a string `id`), only the VALUE moved from a uuid
// to a name-slug.
type ComponentID = string

// UseCaseID is the stable identifier for a UseCase — see ComponentID. The server
// assigns UseCaseID = Slug(UseCase.Name); DynamicView.UseCaseID and
// UseCase.VariationOf carry this slug. A plain string alias.
type UseCaseID = string

// slugNonAlnum collapses every run of non-alphanumeric characters into a single
// hyphen for Slug.
var slugNonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// Slug converts a human-readable entity name into a stable, JSONPath/React-key-safe
// identity token: lowercased, non-alphanumeric runs collapsed to single hyphens,
// leading/trailing hyphens trimmed. It is the deterministic name→id function used
// by the systemDesign finalize pass to assign Component/UseCase/Actor/ActivityNode
// identities from the names the LLM authored (founder decision 2026-06-04:
// name-as-identity, no UUIDs). A name that slugs to "" (e.g. all punctuation)
// yields "" — the finalize pass treats that as an actionable error.
func Slug(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = slugNonAlnum.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

// ArtifactKind discriminates the named Project slots and is used by the generic
// write verbs (commit/reject/withdraw/advancePhase) and the ArtifactModel sealed sum.
// One constant per slot defined across §3.3 and §3.4.
// (projectStateAccess.md §3.1)
//
// NOTE — vocabulary coexistence: this projectstate.ArtifactKind (and
// projectstate.ProjectID) is the TARGET typed-model vocabulary. The older
// internal/resourceaccess ArtifactKind (string-blob names) and ProjectID string
// are being migrated out across tasks T4–T10 and will be deleted when done —
// until then the two coexist intentionally and consumers are migrated
// package-by-package.

// artifactKindStrings backs String — a table lookup rather than a switch (the
// gocyclo-friendly form of flat enum→value dispatch; the exhaustive linter's
// map check enforces a key per variant exactly as it would enforce a case).
var artifactKindStrings = map[ArtifactKind]string{
	KindMission:              "Mission",
	KindGlossary:             "Glossary",
	KindScrubbedRequirements: "ScrubbedRequirements",
	KindVolatilities:         "Volatilities",
	KindCoreUseCases:         "CoreUseCases",
	KindSystem:               "System",
	KindOperationalConcepts:  "OperationalConcepts",
	KindStandardCheck:        "StandardCheck",
	KindPlanningAssumptions:  "PlanningAssumptions",
	KindActivityList:         "ActivityList",
	KindNetwork:              "Network",
	KindNormalSolution:       "NormalSolution",
	KindSubcriticalSolution:  "SubcriticalSolution",
	KindCompressedSolution:   "CompressedSolution",
	KindDecompressedSolution: "DecompressedSolution",
	KindRiskModel:            "RiskModel",
	KindSdpReview:            "SdpReview",
}

// String returns a stable human-readable name for the ArtifactKind.
// Used in error messages and arch-test output.
func (k ArtifactKind) String() string {
	if s, ok := artifactKindStrings[k]; ok {
		return s
	}
	// Unreachable for the 17 defined ArtifactKind values above (the exhaustive
	// linter enforces that every real variant has its own key); kept as a
	// defensive fallback for an out-of-range ordinal.
	return fmt.Sprintf("ArtifactKind(%d)", int(k))
}

// WireName returns the canonical camelCase wire name for the ArtifactKind — the
// STRING discriminator the public typed wire contract uses (the SPA reads
// {"kind":"mission","model":{…}}). This is the single source of truth for the
// kind↔name mapping; the REST DTO layer, the model envelopes, and the OpenAPI
// `ArtifactModelEnvelope.kind` enum all derive from it. Distinct from String(),
// which yields the PascalCase Go-identifier name used in error/diagnostic text.
func (k ArtifactKind) WireName() string {
	// Unknown (out-of-range) ordinals yield "" — MarshalJSON treats "" as
	// "no wire name" and errors.
	return artifactKindWireNames[k]
}

// artifactKindWireNames backs WireName — a table lookup rather than a switch
// (the gocyclo-friendly form of flat enum→value dispatch; the exhaustive
// linter's map check enforces a key per variant exactly as it would enforce a
// case).
var artifactKindWireNames = map[ArtifactKind]string{
	// ---- Phase 1 ----
	KindMission:              "mission",
	KindGlossary:             "glossary",
	KindScrubbedRequirements: "scrubbedRequirements",
	KindVolatilities:         "volatilities",
	KindCoreUseCases:         "coreUseCases",
	KindSystem:               "system",
	KindOperationalConcepts:  "operationalConcepts",
	KindStandardCheck:        "standardCheck",
	// ---- Phase 2 ----
	KindPlanningAssumptions:  "planningAssumptions",
	KindActivityList:         "activityList",
	KindNetwork:              "network",
	KindNormalSolution:       "normalSolution",
	KindSubcriticalSolution:  "subcriticalSolution",
	KindCompressedSolution:   "compressedSolution",
	KindDecompressedSolution: "decompressedSolution",
	KindRiskModel:            "riskModel",
	KindSdpReview:            "sdpReview",
}

// artifactKindByWireName is the inverse of WireName, built once from
// AllArtifactKinds so the two directions can never drift.
var artifactKindByWireName = func() map[string]ArtifactKind {
	m := make(map[string]ArtifactKind, len(AllArtifactKinds()))
	for _, k := range AllArtifactKinds() {
		m[k.WireName()] = k
	}
	return m
}()

// ArtifactKindFromWireName maps a canonical camelCase wire name back to its
// ArtifactKind. Returns (0, false) for an unrecognized name.
func ArtifactKindFromWireName(name string) (ArtifactKind, bool) {
	k, ok := artifactKindByWireName[name]
	return k, ok
}

// MarshalJSON encodes the ArtifactKind as its canonical camelCase wire name
// (a STRING discriminator), so the public typed contract reads
// {"kind":"mission",…} rather than an opaque integer ordinal.
func (k ArtifactKind) MarshalJSON() ([]byte, error) {
	name := k.WireName()
	if name == "" {
		return nil, fmt.Errorf("projectstate: ArtifactKind(%d) has no wire name", int(k))
	}
	return json.Marshal(name)
}

// UnmarshalJSON decodes the string wire name back into the ArtifactKind. For
// backward compatibility with any persisted/legacy integer-ordinal payload it
// also accepts a bare integer.
func (k *ArtifactKind) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		kind, ok := ArtifactKindFromWireName(name)
		if !ok {
			return fmt.Errorf("projectstate: %q is not a recognized ArtifactKind wire name", name)
		}
		*k = kind
		return nil
	}
	var ordinal int
	if err := json.Unmarshal(data, &ordinal); err != nil {
		return fmt.Errorf("projectstate: ArtifactKind must be a string wire name or integer ordinal: %w", err)
	}
	*k = ArtifactKind(ordinal)
	return nil
}

// IsPhase1 reports whether the kind belongs to The Method's Phase 1 (System Design)
// — the phase driven by systemDesignManager. (projectStateAccess.md §3.1)
func (k ArtifactKind) IsPhase1() bool {
	switch k {
	case KindMission,
		KindGlossary,
		KindScrubbedRequirements,
		KindVolatilities,
		KindCoreUseCases,
		KindSystem,
		KindOperationalConcepts,
		KindStandardCheck:
		return true
	case KindPlanningAssumptions, KindActivityList, KindNetwork, KindNormalSolution,
		KindSubcriticalSolution, KindCompressedSolution, KindDecompressedSolution,
		KindRiskModel, KindSdpReview:
		// Phase-2 kinds — same as the default below.
		return false
	default:
		return false
	}
}

// Phase1RequiredKinds returns the ordered set of artifact kinds that must all be
// Committed before Phase 1 can be sealed via advancePhase. Ordering follows the
// Phase-1 design sequence (projectStateAccess.md §3.1, systemDesignManager.md §1.7).
//
// RETIRED STEPS (2026-08-30, founder ruling — Phase-1 step list collapsed):
// KindScrubbedRequirements, KindOperationalConcepts and KindStandardCheck are no
// longer part of the drafting sequence and are therefore NOT required for the seal.
// They are retired IN PLACE — the kinds, their ordinals, their slots and
// IsPhase1()/AllArtifactKinds() membership are all untouched, because the ordinals
// are wire values in every already-committed project.json and existing projects
// still carry those slots. This list is the single source of truth: the phase rail,
// the seal gate, the predecessor chain (glossary now precedes volatilities), the
// catalog progress denominator and downstreamKinds staleness all derive from it.
func Phase1RequiredKinds() []ArtifactKind {
	return []ArtifactKind{
		KindMission,
		KindGlossary,
		KindVolatilities,
		KindCoreUseCases,
		KindSystem,
	}
}

// IsPhase2 reports whether the kind belongs to The Method's Phase 2 (Project Design)
// — the phase driven by projectDesignManager. (projectStateAccess.md §3.1,
// projectDesignManager.md §2.1)
func (k ArtifactKind) IsPhase2() bool {
	switch k {
	case KindPlanningAssumptions,
		KindActivityList,
		KindNetwork,
		KindNormalSolution,
		KindSubcriticalSolution,
		KindCompressedSolution,
		KindDecompressedSolution,
		KindRiskModel,
		KindSdpReview:
		return true
	case KindMission, KindGlossary, KindScrubbedRequirements, KindVolatilities,
		KindCoreUseCases, KindSystem, KindOperationalConcepts, KindStandardCheck:
		// Phase-1 kinds — same as the default below.
		return false
	default:
		return false
	}
}

// IsSolutionKind reports whether the kind is one of the four solution-option slots
// (the four Solution models distinguished by SlotKind). (projectStateAccess.md §3.6)
func (k ArtifactKind) IsSolutionKind() bool {
	switch k {
	case KindNormalSolution,
		KindSubcriticalSolution,
		KindCompressedSolution,
		KindDecompressedSolution:
		return true
	case KindMission, KindGlossary, KindScrubbedRequirements, KindVolatilities,
		KindCoreUseCases, KindSystem, KindOperationalConcepts, KindStandardCheck,
		KindPlanningAssumptions, KindActivityList, KindNetwork, KindRiskModel, KindSdpReview:
		// Every non-solution kind (Phase-1 and the non-solution Phase-2 kinds) —
		// same as the default below.
		return false
	default:
		return false
	}
}

// Phase2RequiredKinds returns the ordered set of artifact kinds that must all be
// Committed before Phase 2 can be sealed via advanceToConstruction. Ordering follows
// the Phase-2 design sequence: planning assumptions → activity list → network → the
// four solution options → risk model → SDP review (projectDesignManager.md §2.4/§6.3,
// the-method-* Project-Design phase order).
func Phase2RequiredKinds() []ArtifactKind {
	return []ArtifactKind{
		KindPlanningAssumptions,
		KindActivityList,
		KindNetwork,
		KindNormalSolution,
		KindDecompressedSolution,
		KindSubcriticalSolution,
		KindCompressedSolution,
		KindRiskModel,
		KindSdpReview,
	}
}

// downstreamKinds returns the artifact kinds that DEPEND on kind — its transitive
// successors in the Method design DAG (F38 staleness, founder ruling 2026-07-05). When an
// artifact re-commits (an amendment), every ALREADY-committed downstream kind has its
// basis shifted and is flagged StaleBasis. The spine is a linear chain across Phase 1 then
// Phase 2 (Phase-2 artifacts depend on the whole Phase-1 design), so downstream = every
// kind strictly AFTER this one in the combined ordering — EXCEPT the four Solution options,
// which are SIBLINGS (all fed by Network, none by each other): amending one Solution does
// not stale the others, only their shared successors (RiskModel, SdpReview).
func downstreamKinds(kind ArtifactKind) []ArtifactKind {
	order := append(Phase1RequiredKinds(), Phase2RequiredKinds()...)
	idx := -1
	for i, k := range order {
		if k == kind {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	out := make([]ArtifactKind, 0, len(order)-idx-1)
	for _, k := range order[idx+1:] {
		if kind.IsSolutionKind() && k.IsSolutionKind() {
			continue // sibling solution options do not depend on each other
		}
		out = append(out, k)
	}
	return out
}

// SolutionKinds returns the four solution-option slot kinds in the SDP-review row
// order (normal, decompressed-normal, subcritical, compressed).
func SolutionKinds() []ArtifactKind {
	return []ArtifactKind{
		KindNormalSolution,
		KindDecompressedSolution,
		KindSubcriticalSolution,
		KindCompressedSolution,
	}
}

// RepoCredential is the provider-neutral, SHORT-LIVED bearer credential the
// Manager threads into every provider-touching projectStateAccess verb
// (projectStateAccess.md §REWORK.4). It is the credential
// sourceControlAccess.GetInstallationToken MINTS, and the Manager carries it down
// as a caller-supplied parameter — projectStateAccess NEVER calls
// sourceControlAccess itself (RA-never-calls-RA / NoSideways).
//
// SHAPE-MATCHED, NOT IMPORTED. The contract says RepoCredential is "the same
// opaque value type sourceControlAccess.md §3.2 defines — referenced, not
// redefined." The Method's layer rule (NoSideways: a ResourceAccess imports no
// sibling ResourceAccess, arch-checker-enforced) forbids projectstate importing
// the sourcecontrol package, so the layer-legal realization of "referenced, not
// redefined" is a LOCAL value type of the IDENTICAL shape ({Bytes, ExpiresAt}).
// The two are structurally identical opaque carriers; the Manager constructs this
// one from the credential getInstallationToken returned. (See C-PA-R log §"contract
// gaps flagged" — the architect may prefer promoting RepoCredential to framework-go
// so both RAs reference one definition; until then the shape-match is the
// layer-legal equivalent.)
//
// PROVIDER-NEUTRAL: carries NO ghs_ prefix, NO installation id, NO App JWT. Bytes
// is write-only at this consumer — presented to the git transport, never logged,
// persisted, parsed, or compared.

// Bytes is the opaque bearer secret (the installation token's bytes). Presented
// to the git remote; never inspected here.

// ExpiresAt is when the Manager re-mints (calls getInstallationToken again).
// Carried for parity with the source type; this RA does not act on it (the
// Manager owns re-mint timing).

// IsZero reports whether the credential is empty. A zero credential is only valid
// for the LOCAL on-disk-git profile (a trivially-valid local credential,
// projectStateAccess.md §REWORK.4 LOCAL note); against a remote GitHub it is a
// caller pre-condition violation surfaced as fwra.ContractMisuse.
func (c RepoCredential) IsZero() bool { return len(c.Bytes) == 0 }

// LocalRepoCredential is the trivially-valid credential the LOCAL deployment
// profile (on-disk git) threads — the same parameter, a no-op value. It signals
// the git-data layer to attach no HTTP auth (a file:// remote needs none).
func LocalRepoCredential() RepoCredential { return RepoCredential{Bytes: []byte("local")} }

// designsession.go implements the generated DesignSessionAccess contract
// (contract.designSessionAccess.schema.json) — the ONE component the
// branch/ledger/provenance/reconcile capability-fallback chains collapse into. Each
// method here is the SAME fallback chain the systemdesign/projectdesign Managers'
// custom activities (activities_custom.go, reviewledger.go) used to run INLINE over
// their ProjectStateAccess dependency, copied verbatim MINUS the Temporal/mapErr
// concerns (error mapping now stays Manager-side, in the generated activity layer, via
// fwmanager.MapError over the plain fwra.Error this IMPL returns).
//
// designSessionAccess WRAPS a base ProjectStateAccess rather than being implemented
// directly on *projectStateGitAdapter (the sole production ProjectStateAccess): the
// eight DesignSessionAccess verb NAMES collide with methods *projectStateGitAdapter
// already exports for a DIFFERENT wire shape — e.g. ReadProjectOnBranch(rc, projectID,
// branch) (Project, error) on ProjectStateAccess vs ReadProjectOnBranch(rc, projectID,
// branch) (ProjectEnvelope, error) here. Go does not allow two same-named methods with
// different signatures on one receiver, so this facade is a distinct type.
//
// The branch/ledger/reconcile/stale-ack verbs are REQUIRED members of the generated
// ProjectStateAccess contract (project.json), so every method below is a direct
// forward — no capability assert, no fallback, CommitArtifactWithProvenance included.
type designSessionAccess struct {
	base designSessionBase
}

// designSessionBase is the design-session facet's view of its base: the public
// (post-C-cleanup, pruned) ProjectStateAccess contract PLUS the on-branch design-session
// verbs. Those verbs moved off the projectStateAccess contract surface onto the
// designSessionAccess facet contract (state reconciliation, Wave 1), but the SAME concrete
// GitStore adapter still implements them — this facet reaches them through the wider base
// method set rather than the narrowed public port. This is a port/interface bookkeeping
// split, not a behavior change.
type designSessionBase interface {
	ProjectStateAccess
	ReadProjectOnBranch(rc fwra.Context, projectID ProjectID, branch string) (Project, error)
	StageArtifactForReviewOnBranch(rc fwra.Context, projectID ProjectID, expectedVersion Version, branch string, model ArtifactModel, idempotencyKey fwra.IdempotencyKey) (Version, error)
	CommitArtifactWithProvenance(rc fwra.Context, projectID ProjectID, expectedVersion Version, kind ArtifactKind, approvedBy, draftedBy string) (Version, error)
	ReconcileBranchFromMain(rc fwra.Context, projectID ProjectID, expectedVersion Version, branch string, kinds []ArtifactKind, idempotencyKey fwra.IdempotencyKey) (Version, error)
	SeedReviewCommentsOnBranch(rc fwra.Context, projectID ProjectID, expectedVersion Version, branch string, kind ArtifactKind, round int64, comments []ReviewComment, replies []ReviewReply, idempotencyKey fwra.IdempotencyKey) (Version, error)
}

var _ DesignSessionAccess = (*designSessionAccess)(nil)

// NewDesignSessionAccess wraps base. Every folded verb forwards straight to base,
// CommitArtifactWithProvenance included: the provenance-less CommitArtifact fallback was
// deleted in dct4 (every production base stamps provenance, so the fallback was
// unreachable), which makes provenance stamping a REQUIRED member of designSessionBase.
func NewDesignSessionAccess(base ProjectStateAccess) DesignSessionAccess {
	// The design-session facet REQUIRES a base that also implements the on-branch verbs
	// (see designSessionBase). Every production ProjectStateAccess is a *GitStore adapter
	// that does; a base without them is a wiring error, caught here at construction.
	full, ok := base.(designSessionBase)
	if !ok {
		panic("projectstate.NewDesignSessionAccess: base does not implement the on-branch design-session verbs")
	}
	return &designSessionAccess{base: full}
}

// NewGitLocalDesignSessionAccess builds the LOCAL git designSessionAccess port
// (composegen variant token GitLocal, B6) by wrapping its OWN LOCAL
// projectStateAccess instance — a second, functionally-equivalent *GitStore
// addressing the same repo, mirroring the gitActivityStatusAccess variant
// constructors (gitadapter.go).
func NewGitLocalDesignSessionAccess(repoURL string) DesignSessionAccess {
	return NewDesignSessionAccess(NewGitLocalProjectStateAccess(repoURL))
}

// NewGitHubDesignSessionAccess builds the CLOUD git designSessionAccess port
// (composegen variant token GitHub, B6).
func NewGitHubDesignSessionAccess(webHost, account string, catalog ProjectCatalog, minter CredentialMinter) (DesignSessionAccess, error) {
	psa, err := NewGitHubProjectStateAccess(webHost, account, catalog, minter)
	if err != nil {
		return nil, err
	}
	return NewDesignSessionAccess(psa), nil
}

// ReadProjectOnBranch subsumes the old ReadProjectActivity (branch=="") and
// ReadProjectOnBranchActivity: forwards straight to base (branch=="" reads the
// default/main — a guarantee the generated ProjectStateAccess contract now makes
// uniformly). Returns the envelope directly so the Temporal payload (once a Manager
// consumes this) stays a concrete projection.
func (s *designSessionAccess) ReadProjectOnBranch(rc fwra.Context, projectID ProjectID, branch string) (ProjectEnvelope, error) {
	proj, err := s.base.ReadProjectOnBranch(rc, projectID, branch)
	if err != nil {
		return ProjectEnvelope{}, err
	}
	return EncodeProject(proj)
}

// ReadStalePlansOnBranch is StaleForms over the document on branch ("" = main): each recorded plan
// whose form changed under it, to the digest of the form it owes. It is its own read because the
// computation derives every plan's form (about 9 s on the own project's first read of a version):
// only the delivery walk's stale-plan checks need it, so ReadProjectOnBranch's envelope does not carry
// it. A cancelled rc stops it between forms. The result names the version of the document it judged,
// so a caller pairing it with a read of its own can tell when the branch moved between the two.
func (s *designSessionAccess) ReadStalePlansOnBranch(rc fwra.Context, projectID ProjectID, branch string) (StalePlanDigests, error) {
	proj, err := s.base.ReadProjectOnBranch(rc, projectID, branch)
	if err != nil {
		return StalePlanDigests{}, err
	}
	stale, err := StaleForms(rc, &proj, nil)
	if err != nil {
		return StalePlanDigests{}, err
	}
	return StalePlanDigests{Version: proj.Version, Plans: stale}, nil
}

// StalePlanDigests is ReadStalePlansOnBranch's result: the plans stale in one version of the document.
type StalePlanDigests struct {
	// Version is the version of the document judged.
	Version Version `json:"version"`
	// Plans is each stale plan's key to the digest of the form it owes ("" when its form no longer
	// derives).
	Plans map[string]string `json:"plans"`
}

// UnmarshalJSON decodes the {version, plans} form, and the bare plan map a history recorded before
// Task 6.15 holds (an activity result of the old shape: the delivery walk replays it on its
// pre-changeStaleReadJudged path, which never reads Version). A payload that is neither is an error.
func (d *StalePlanDigests) UnmarshalJSON(raw []byte) error {
	type versioned StalePlanDigests
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var v versioned
	if err := dec.Decode(&v); err == nil {
		*d = StalePlanDigests(v)
		return nil
	}
	var legacy map[string]string
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return fmt.Errorf("stale plan digests: neither {version, plans} nor a plan map: %w", err)
	}
	*d = StalePlanDigests{Plans: legacy}
	return nil
}

// StageArtifactForReviewOnBranch decodes the wire envelope into the concrete typed
// model, then forwards straight to base.
//
// The parameter is the codable ModelEnvelope (envelope.go), NOT the sealed
// ArtifactModel interface (B9 follow-up ruling): the op crosses a Temporal Activity
// boundary, and the default JSON DataConverter cannot decode into a non-empty
// interface parameter — the envelope is the SAME wire carrier the retired Manager-side
// custom activities always shipped across that boundary; the decode simply moved DOWN
// here, exactly where the old activity body ran it. A decode failure returns the plain
// Decode error unwrapped (NOT an fwra.Error) — byte-for-byte the class the old
// activity surfaced: fwmanager.MapError passes non-layer errors through untagged, so
// the Temporal error type/retryability is unchanged.
func (s *designSessionAccess) StageArtifactForReviewOnBranch(rc fwra.Context, projectID ProjectID, expectedVersion Version, branch string, model ModelEnvelope, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	decoded, err := requireStagedModel("StageArtifactForReview", model)
	if err != nil {
		return 0, err
	}
	return s.base.StageArtifactForReviewOnBranch(rc, projectID, expectedVersion, branch, decoded, idempotencyKey)
}

// CommitArtifactWithProvenance records commit provenance (committedAt/approvedBy/
// draftedBy) atomically with the commit. Absent provenance is allowed (empty strings).
func (s *designSessionAccess) CommitArtifactWithProvenance(rc fwra.Context, projectID ProjectID, expectedVersion Version, kind ArtifactKind, approvedBy, draftedBy string) (Version, error) {
	return s.base.CommitArtifactWithProvenance(rc, projectID, expectedVersion, kind, approvedBy, draftedBy)
}

// ReconcileBranchFromMain overlays main's every slot except the preserved ones onto the
// activity-branch tip (F80c). The "a non-empty branch is required" invariant is the
// CONCRETE substrate's business rule (GitStore rejects branch=="" as fwra.ContractMisuse),
// not a capability the wrapper synthesizes — the old NotFound-when-unsupported-or-empty
// fallback here was permanently dormant (every production ProjectStateAccess supported
// reconcile unconditionally).
//
// The generated parameter list is the PRESERVE SET end to end as of stage 4b2 Task 7 — the
// one-element shim stage 4b2 Task 6 left here (it forwarded []ArtifactKind{kind}, because the
// wire still carried one kind between the two commits) is gone, and so is the Manager-side
// refusal that stopped a multi-slot lifecycle from losing three drafts to it. An EMPTY set is
// not a mistake: it preserves nothing and adopts main's every slot, which is the construction
// case (Test_ReconcileBranchFromMain_EmptySetAdoptsMainEntirely pins it).
func (s *designSessionAccess) ReconcileBranchFromMain(rc fwra.Context, projectID ProjectID, expectedVersion Version, branch string, kinds []ArtifactKind, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	return s.base.ReconcileBranchFromMain(rc, projectID, expectedVersion, branch, kinds, idempotencyKey)
}

// SeedReviewCommentsOnBranch appends the F38 amendment reopening feedback as OPEN
// ledger entries (no status change). Forwards straight to base.
func (s *designSessionAccess) SeedReviewCommentsOnBranch(rc fwra.Context, projectID ProjectID, expectedVersion Version, branch string, kind ArtifactKind, round int64, comments []ReviewComment, replies []ReviewReply, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	return s.base.SeedReviewCommentsOnBranch(rc, projectID, expectedVersion, branch, kind, round, comments, replies, idempotencyKey)
}

// envelope.go is the ONE Manager-Temporal-boundary wire codec for the sealed
// ArtifactModel sum + the head-state Project aggregate, promoted down from the
// near-duplicate codec.go the projectdesign and systemdesign Managers each carried
// (designSessionAccess promotion — the branch/ledger/provenance/reconcile capability
// chains those two Managers' custom activities ran over optional ProjectStateAccess
// extensions move into this package's own IMPL; ReadProjectOnBranch returns
// ProjectEnvelope directly so the Temporal payload stays a concrete projection and the
// Manager layer no longer owns this decode).
//
// Reconciled from projectdesign/codec.go + systemdesign/codec.go: modelEnvelope was
// byte-identical between the two; projectEnvelope/slotEnvelope were near-identical
// with two deliberate systemdesign-only additions, both preserved here:
//
//   - Research (F16 payload-slimming): Phase-2 project design deliberately does NOT
//     carry the research corpus across the Activity boundary — a single source can be
//     a whole 660KB book, and Phase-2 never reads it. projectdesign's OWN codec.go
//     never declared the field at all, and its own test
//     (Test_encodeProject_DropsResearchCorpus) asserts the wire payload never even
//     contains a "research" KEY, not merely an empty one — a plain (non-pointer)
//     struct field's `omitempty` does NOT suppress the key in encoding/json, so the
//     field here is a POINTER: nil unless a caller opts in. EncodeProject leaves it
//     nil; systemdesign's codec.go assigns `env.Research = &p.Research` itself after
//     calling EncodeProject (its mission-draft step legitimately weaves the corpus
//     titles in).
//   - CritiqueVerdict / CritiqueNotes (D-MSD-Δ PM-critique carrier): systemdesign-only
//     feature, but carried HERE unconditionally (unlike Research) because they are
//     small strings, always empty for a Manager that never sets them (projectdesign),
//     and cleared on every status transition regardless (statusTransition,
//     slotcodec.go) — no payload-size or wire-shape hazard in sharing them.
//
// construction/codec.go's projectEnvelope/encodeProject was DELIBERATELY NOT part of
// the original move (a structurally different, far narrower flat projection of exactly
// the concrete fields the construction pump's eligibility selection reads) — but the
// B8 follow-up FOLDED it in rather than keep a purpose-specific parallel envelope
// forking the codec: ProjectEnvelope now also carries the three Phase-3
// construction-fidelity sections construction's pump needs and the Slots map could not
// express (they are top-level Project fields OUTSIDE slotTable, not ArtifactSlots):
//
//   - ActivityExecution / ServiceContracts (maps, omitempty): the per-activity
//     construction head-state (NotStarted/Running/Done + phase completions) the pump's
//     eligibility selection walks, and the per-component contract corpus its hydrate
//     step resolves against. nil for every project construction never touched, so the
//     keys are structurally ABSENT from every pd/sd wire payload (byte-identical to the
//     pre-B8 envelope — pinned by TestProjectEnvelope_NoConstructionState_OmitsConstructionKeys).
//   - ReviewPolicy (*ReviewPolicy, omitempty): the committed human-approval-gate
//     configuration the per-activity spine's phase gate snapshots at workflow start. A
//     POINTER for the same reason Research is (a plain struct field's omitempty does
//     NOT suppress the key in encoding/json); nil unless the policy is non-zero.
//
// Unlike Research (caller-opt-in, F16 payload-slimming — a single corpus source can be
// a whole 660KB book), these three are SMALL and EncodeProject populates them
// unconditionally when present: the construction Manager reads through the generated
// designSessionAccess.readProjectOnBranch invoker and has no seam to opt in after the
// fact, and every non-construction project carries none of them anyway.
// construction/codec.go is deleted; its former decode semantics (committed-slot
// restore for Network/ActivityList) are subsumed by the Slots map's own
// status-faithful round-trip.

// ModelEnvelope is the wire form of one typed ArtifactModel: the STRING kind
// discriminator + the concrete model's own JSON under "model"
// ({"kind":"mission","model":{…}}). A nil model encodes as the zero envelope (Model
// empty), which decodes back to a nil model.
type ModelEnvelope struct {
	Kind  ArtifactKind    `json:"kind"`
	Model json.RawMessage `json:"model,omitempty"`
}

// EncodeModel wraps a (possibly nil) typed model into its envelope.
func EncodeModel(model ArtifactModel) (ModelEnvelope, error) {
	if model == nil {
		return ModelEnvelope{}, nil
	}
	raw, err := json.Marshal(model)
	if err != nil {
		return ModelEnvelope{}, fmt.Errorf("encode model %s: %w", model.Kind(), err)
	}
	return ModelEnvelope{Kind: model.Kind(), Model: raw}, nil
}

// HasModel reports whether the envelope carries a model. An empty payload IS the
// documented "no model yet" state (a slot that has never been drafted); callers that
// accept that state ask HasModel first and keep a nil model, and Decode refuses it.
func (e ModelEnvelope) HasModel() bool {
	return len(e.Model) > 0
}

// requireStagedModel is the stage writes' half of the read-back-parity invariant: a
// model staged on a branch must satisfy the SAME required-field strictness the branch's
// read-back (decodeSlotsMap) applies, or the stage succeeds and every later read of that
// branch fails to decode — the write and the read disagreeing about what a valid model
// is. A refusal is ContractMisuse: the caller sent a model its own reader would reject.
func requireStagedModel(verb string, model ModelEnvelope) (ArtifactModel, error) {
	if !model.HasModel() {
		return nil, fwra.New(fwra.ContractMisuse, "projectstate."+verb+": empty model envelope")
	}
	if err := RequireModelFields(model.Kind, model.Model); err != nil {
		return nil, fwra.New(fwra.ContractMisuse, "projectstate."+verb+": "+err.Error())
	}
	decoded, err := model.Decode()
	if err != nil {
		return nil, fwra.New(fwra.ContractMisuse, "projectstate."+verb+": undecodable model envelope: "+err.Error())
	}
	// FIX-007: the contract-key invariant the read-back enforces, held at the stage too —
	// a System staged off the derivation would otherwise land and leave the branch unreadable.
	if err := requireSystemContractKeys(decoded); err != nil {
		return nil, fwra.New(fwra.ContractMisuse, "projectstate."+verb+": "+err.Error())
	}
	return decoded, nil
}

// Decode reconstructs the concrete typed model from its envelope. An empty envelope
// is an error (ask HasModel first where "no model yet" is a legitimate value).
//
// Decode is STRUCTURAL only. It runs inside workflow code (ProjectEnvelope.Decode on a
// read activity's result), so a semantic rule here would change what an already
// recorded history decodes to the day the rule changes — a replay break — and would
// refuse documents the read activity already accepted. Required-field strictness
// (RequireModelFields) lives at the boundaries that must agree byte-for-byte: the
// stage writes (requireStagedModel), putDraftModel, and the read-back codec
// (decodeSlotsMap).
func (e ModelEnvelope) Decode() (ArtifactModel, error) {
	if !e.HasModel() {
		return nil, fmt.Errorf("decode model %s: empty envelope (no model)", e.Kind)
	}
	model, ok := NewModelForKind(e.Kind)
	if !ok {
		return nil, fmt.Errorf("decode model: no concrete type for kind %s", e.Kind)
	}
	if err := json.Unmarshal(e.Model, model); err != nil {
		return nil, fmt.Errorf("decode model %s: %w", e.Kind, err)
	}
	if sol, isSol := model.(*Solution); isSol {
		// The four Solution slots share one concrete type distinguished by SlotKind;
		// the envelope Kind is authoritative. NewModelForKind pre-sets SlotKind, but
		// belt-and-suspenders: re-apply it after unmarshal in case the JSON had a
		// stale or differing value.
		sol.SlotKind = e.Kind
	}
	return model, nil
}

// SameArtifactModel reports whether two typed models are byte-identical in their
// canonical JSON form. Go marshals a given concrete struct deterministically (field
// order is declaration order; map keys are sorted), so this is a stable, replay-safe
// value comparison the workflow goroutine may call directly (no I/O). Used by the
// amendment no-change guard: when an amendment session's branch read-back is identical
// to the committed main model, the draft advanced the branch by nothing, so there is
// no change to review or merge and the session must land at the failed gate rather than
// 422 on an effectively-empty PR.
//
// PROMOTED CO-AUTHOR HELPER (code-health-phase-bd task D3): moved down from the
// near-duplicate coauthorartifact.go/coauthorphase2artifact.go the systemdesign and
// projectdesign Managers each carried, same category as the ModelEnvelope codec above.
func SameArtifactModel(a, b ArtifactModel) (bool, error) {
	ea, err := EncodeModel(a)
	if err != nil {
		return false, err
	}
	eb, err := EncodeModel(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(ea.Model, eb.Model), nil
}

// artifactSlotWire is ArtifactSlot's plain-JSON shadow: every field verbatim
// EXCEPT Model, which is re-typed to ModelEnvelope. ArtifactModel is a sealed sum
// (Kind() + isArtifactModel()) with no exported concrete type on the wire, so a
// bare json.Marshal/Unmarshal of ArtifactSlot cannot round-trip a populated Model:
// Marshal flattens the concrete model's fields with no type discriminator, and
// Unmarshal then has no way to know which concrete type to allocate for the
// interface field ("cannot unmarshal object into Go struct field ...Model of
// type projectstate.ArtifactModel"). The git/postgres substrates never hit this —
// they carry their OWN equivalent envelope logic (slotJSON, encodeSlotsMap/
// decodeSlotsMap) and never call plain json.Marshal on a whole Project or
// ArtifactSlot. The gap is real for any OTHER consumer that does: notably a
// Temporal activity boundary (the default DataConverter is encoding/json), the
// first of which is operationsManager's projectStateAccess.readProject invoker
// (Task 2, operations/deploy.go — assembleDesiredState).
type artifactSlotWire struct {
	Status ArtifactReviewStatus `json:"Status"`
	// Model is carried as raw JSON (NOT ModelEnvelope) so UnmarshalJSON below can
	// distinguish "no model" (absent/null) from a malformed non-envelope shape
	// (review finding: decoding a flattened {"Model":{...}} with no "kind"
	// discriminator must not silently drop the model) BEFORE any zero-value
	// ambiguity creeps in — ArtifactKind's zero value is KindMission, a real,
	// meaningful kind, so a decoded-but-defaulted Kind is not itself distinguishable
	// from a genuine Mission-kind envelope; only the RAW shape (does a "kind" key
	// exist at all?) can tell the two apart.
	Model           json.RawMessage `json:"Model"`
	Notes           string          `json:"Notes"`
	CritiqueVerdict string          `json:"CritiqueVerdict"`
	CritiqueNotes   string          `json:"CritiqueNotes"`
	ReviewThread    []ReviewComment `json:"reviewThread,omitempty"`
	Revisions       int64           `json:"Revisions"`
	StaleBasis      bool            `json:"StaleBasis"`
	StaleBasisCause *StaleCause     `json:"StaleBasisCause,omitempty"`
	Provenance      *Provenance     `json:"Provenance,omitempty"`
}

// MarshalJSON gives ArtifactSlot a safe, self-contained JSON round-trip (see
// artifactSlotWire): Model is re-encoded as its {kind, model} ModelEnvelope via
// EncodeModel — the SAME mechanism the git/postgres substrate codecs use — rather
// than encoding/json's default interface-flattening behavior, which
// UnmarshalJSON below could never reconstruct.
func (s ArtifactSlot) MarshalJSON() ([]byte, error) {
	env, err := EncodeModel(s.Model)
	if err != nil {
		return nil, err
	}
	envRaw, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("encode ArtifactSlot.Model envelope: %w", err)
	}
	return json.Marshal(artifactSlotWire{
		Status:          s.Status,
		Model:           envRaw,
		Notes:           s.Notes,
		CritiqueVerdict: s.CritiqueVerdict,
		CritiqueNotes:   s.CritiqueNotes,
		ReviewThread:    s.ReviewThread,
		Revisions:       s.Revisions,
		StaleBasis:      s.StaleBasis,
		StaleBasisCause: s.StaleBasisCause,
		Provenance:      s.Provenance,
	})
}

// parseArtifactModelWireField parses artifactSlotWire.Model's raw bytes into its
// {kind, model} ModelEnvelope, distinguishing three cases: (1) absent/JSON-null — the
// zero envelope, whose HasModel is false ("no model yet"); (2) a well-formed
// {"kind":...,"model":...} envelope — returned for ModelEnvelope.Decode (an envelope
// with a kind but no model, which is how MarshalJSON writes a nil model, also has
// HasModel false); (3) anything else (a bare/flattened object with no "kind"
// discriminator, e.g. a producer that wrote json.Marshal(concreteModel) directly
// instead of through EncodeModel) — an explicit error rather than silently
// discarding the model (review finding: silent data loss is the wrong failure
// mode; no such producer exists today, but decoding must fail loudly if one ever
// does). Presence of "kind" is checked structurally (a map probe) rather than by
// the DECODED Kind value, because ArtifactKind's zero value (KindMission) is a
// real kind — an absent key and a genuine Mission envelope are NOT
// distinguishable after decoding into ModelEnvelope, only before.
func parseArtifactModelWireField(raw json.RawMessage) (ModelEnvelope, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return ModelEnvelope{}, nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return ModelEnvelope{}, fmt.Errorf("decode ArtifactSlot.Model: %w", err)
	}
	if _, hasKind := probe["kind"]; !hasKind {
		return ModelEnvelope{}, fmt.Errorf("decode ArtifactSlot.Model: present but not a {kind,model} envelope (no \"kind\" discriminator) — refusing to silently drop it")
	}
	var env ModelEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return ModelEnvelope{}, fmt.Errorf("decode ArtifactSlot.Model: %w", err)
	}
	return env, nil
}

// UnmarshalJSON is MarshalJSON's inverse: decode into the wire shadow, then
// reconstruct the concrete ArtifactModel from its raw Model bytes
// (parseArtifactModelWireField + ModelEnvelope.Decode, which dispatches on the
// envelope's own Kind — the same NewModelForKind lookup decodeSlotsMap uses, just
// driven by the envelope's kind field instead of an out-of-band map key). An
// envelope without a model leaves Model nil ("no model yet").
func (s *ArtifactSlot) UnmarshalJSON(data []byte) error {
	var w artifactSlotWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	env, err := parseArtifactModelWireField(w.Model)
	if err != nil {
		return err
	}
	var model ArtifactModel
	if env.HasModel() {
		decoded, err := env.Decode()
		if err != nil {
			return err
		}
		model = decoded
	}
	s.Status = w.Status
	s.Model = model
	s.Notes = w.Notes
	s.CritiqueVerdict = w.CritiqueVerdict
	s.CritiqueNotes = w.CritiqueNotes
	s.ReviewThread = w.ReviewThread
	s.Revisions = w.Revisions
	s.StaleBasis = w.StaleBasis
	s.StaleBasisCause = w.StaleBasisCause
	s.Provenance = w.Provenance
	return nil
}

// AmendmentNoChangeReason renders the human "why" for the StageDraftFailed screen when
// an amendment session's draft committed nothing that changed the artifact — the branch
// read-back is byte-identical to the committed main model, so there is no advancement to
// open a PR on (opening one would 422 "no commits between base and head"). A Retry
// re-runs the amendment; a Withdraw abandons it.
//
// PROMOTED CO-AUTHOR HELPER (code-health-phase-bd task D3): see SameArtifactModel above.
func AmendmentNoChangeReason() string {
	return "the amendment draft committed no changes to the artifact — there is nothing to review or merge — retry or withdraw"
}

// ReadBackDecodeFailedReason renders the human "why" for the StageDraftFailed screen when
// the committed draft READS BACK MALFORMED (QA F36): the CI validate went GREEN (its Go
// mirror types the offending enum as a free string) but the server codec rejects the value
// on read-back (a closed-enum field carrying free prose). It frames it distinctly from a
// CI failure and carries the decode diagnostic so a Retry redrafts with full visibility.
//
// PROMOTED CO-AUTHOR HELPER (code-health-phase-bd task D3): see SameArtifactModel above.
func ReadBackDecodeFailedReason(decodeMsg string) string {
	if strings.TrimSpace(decodeMsg) == "" {
		return "the committed draft could not be read back — its typed shape is invalid — retry or withdraw"
	}
	return "the committed draft could not be read back — its typed shape is invalid: " + decodeMsg + " — retry or withdraw"
}

// OpenReviewCommentIDs returns the ids of every OPEN CHANGE-REQUEST — the comments that
// gate approve (review-ledger §4). Open QUESTIONS never gate (question-comments §approve),
// so they are excluded. Empty ⇒ approve is unblocked.
//
// PROMOTED CO-AUTHOR HELPER (code-health-phase-bd task D3): see SameArtifactModel above.
func OpenReviewCommentIDs(thread []ReviewComment) []string {
	var ids []string
	for _, c := range thread {
		if ReviewCommentBlocksApprove(c) {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// AmendmentIndexFor derives the amendment index (revision number) a fresh reopening of a
// COMMITTED artifact slot should carry (the review-ledger SEED of the reopening
// feedback). It keys off THE AMENDMENT CONDITION — the slot is COMMITTED — NOT off any
// Revisions magnitude. A committed slot is an amendment even when its Revisions reads 0
// (a slot committed BEFORE the Revisions field existed): the floor of 1 guarantees every
// committed slot yields an index >= 1, so a workflow's Amendment>0 checks are a faithful
// proxy for "committed at request time." A non-committed slot
// (drafting/awaiting/rejected/withdrawn/none) returns 0 — the normal (non-amendment) path.
//
// PROMOTED CO-AUTHOR HELPER (code-health-phase-bd task D3): see SameArtifactModel above.
//
// The DESIGN BRANCH SCHEME that this index used to name is retired (stage 4b2): there is
// one activity branch per activity now, and `-amend-N` goes with the amendment-UX
// follow-up. The INDEX stays, because five commit-transition sites below reason from it
// about why the commit bump is monotonic, and that argument is about commits, not branches.
func AmendmentIndexFor(slot ArtifactSlot) int {
	if slot.Status != ReviewCommitted {
		return 0
	}
	if slot.Revisions < 1 {
		return 1 // pre-field committed slot: grandfathered to revision 1
	}
	return int(slot.Revisions)
}

// The per-artifact design SESSION branch resolver (`aiarch-design/{project}/{kind}`, plus the
// F38 `-amend-N` suffix) is DELETED here (stage 4b2). Spec §5.3 unified on ONE branch per
// ACTIVITY — activity/{activityId}, which openActivityRow already opens and which a design
// job creates on a local venue exactly as a construction job does — and 4b1 left this
// resolver with a single caller that was itself dead by type (the question-seed branch).
// The last live design-session branch on this repo's remote,
// refs/heads/aiarch-design/archistrator/0-amend-1, is NOT deleted by deleting this function.

// SlotEnvelope is the wire form of one Project slot across a Temporal boundary: the
// review status + the model envelope.
type SlotEnvelope struct {
	Status ArtifactReviewStatus `json:"status"`
	Notes  string               `json:"notes,omitempty"`
	Model  ModelEnvelope        `json:"model"`
	// CritiqueVerdict / CritiqueNotes carry the first-class PM-critique read-back
	// carrier (D-MSD-Δ amendment) across the boundary — see the package doc above for
	// why these are shared unconditionally while Research is not. omitempty keeps the
	// payload byte-identical for every slot a critique never touched.
	CritiqueVerdict string `json:"critiqueVerdict,omitempty"`
	CritiqueNotes   string `json:"critiqueNotes,omitempty"`
	// ReviewThread carries the DURABLE review ledger across the Temporal boundary
	// (F48): without it, a branch-aware read silently drops the reject-with-comments
	// append even though it lives in the branch git. omitempty keeps the payload
	// byte-identical for every slot the ledger never touched.
	ReviewThread []ReviewComment `json:"reviewThread,omitempty"`
}

// ProjectEnvelope is the wire form of the head-state Project across the
// ReadProjectActivity / DesignSessionAccess.ReadProjectOnBranch boundary: the
// identity/version/phase plus every populated slot keyed by kind ordinal. Empty slots
// are omitted. See the package doc above for why Research is a pointer.
type ProjectEnvelope struct {
	ID      ProjectID `json:"id"`
	Version Version   `json:"version"`
	Phase   Phase     `json:"phase"`
	// Research is nil unless a caller opts in (systemdesign's codec.go does, right
	// after calling EncodeProject); nil ⇒ omitempty drops the "research" key from the
	// wire payload entirely, matching projectdesign's own never-declared-the-field
	// behavior byte-for-byte.
	Research *ResearchCorpus               `json:"research,omitempty"`
	Slots    map[ArtifactKind]SlotEnvelope `json:"slots,omitempty"`

	// ActivityExecution / ServiceContracts / ReviewPolicy are the Phase-3
	// construction-fidelity sections (B8 follow-up — see the package doc above): the
	// top-level Project fields outside slotTable() that construction's pump reads
	// across the designSessionAccess.readProjectOnBranch boundary. All three are
	// structurally absent from the wire payload (omitempty) for every project
	// construction never touched, keeping the pd/sd payloads byte-identical to the
	// pre-B8 envelope.
	ActivityExecution map[string]ActivityExecution `json:"activityExecution,omitempty"`
	// LegacyActivityConstruction is the envelope's half of the read-both tolerance: a
	// RECORDED Temporal history replays its own activity results verbatim, and two of the
	// thirteen construction replay fixtures carry this member under its pre-rename name.
	// Decode falls back to it exactly as decodeProjectDoc does, so a fixture recorded
	// before the break still decodes to the rows the workflow decided on. Never encoded.
	LegacyActivityConstruction map[string]LegacyActivityConstructionRow `json:"activityConstruction,omitempty"`
	ServiceContracts           map[string]ServiceContract               `json:"serviceContracts,omitempty"`
	ReviewPolicy               *ReviewPolicy                            `json:"reviewPolicy,omitempty"`
	RuleWaivers                []RuleWaiver                             `json:"ruleWaivers,omitempty"`
	// TestingState is the fourth construction-fidelity section (deterministic component
	// testing, §6.5): the venue's recorded runs (.testingState.checkRuns) live on the
	// ACTIVITY BRANCH until finalizeWalk merges it, and the testing gate reads them across
	// this boundary — readProjectOnBranch is the one branch-aware read a workflow has, and
	// without this member it decoded a project with no runs on it. omitempty keeps every
	// payload without a testing state byte-identical to before.
	TestingState *TestingState `json:"testingState,omitempty"`
	// PlanHoleDigests stands in for .phaseArtifacts.testPlan across this boundary, where the
	// plans themselves would risk the payload limit. A plan's review compares them against a plan
	// defect report's baseline (PlanHoleDigests). omitempty keeps a planless payload as it was.
	PlanHoleDigests map[string]string `json:"planHoleDigests,omitempty"`
	// UpstreamDefects cross this boundary for the reporting activity's walk, which reads them
	// off its branch. omitempty keeps a payload without one byte-identical to before.
	UpstreamDefects []UpstreamDefectReport `json:"upstreamDefects,omitempty"`
	// ModuleDir is the project's Go module directory (agent task spec): the task spec's
	// edit scope and command checks are rooted there, so a spec resolved off this envelope
	// must see it to hash the same as one resolved off the checkout. omitempty keeps every
	// payload of a root-module project byte-identical to before.
	ModuleDir string `json:"moduleDir,omitempty"`
	// WorkspaceRepos carries Project.WorkspaceRepos, so a spec resolved off the envelope
	// scopes a workspace-repo path exactly as one resolved off the checkout.
	WorkspaceRepos []WorkspaceRepo `json:"workspaceRepos,omitempty"`
	// Regenerate carries Project.Regenerate (ruling C), so a spec resolved off the envelope
	// derives the same regenerations as one resolved off the checkout.
	Regenerate []ModuleRegeneration `json:"regenerate,omitempty"`

	// OperatorPaused / PauseReason carry the operator's RECORDED pause
	// (RecordOperatorPaused) across the boundary: the construction pump's
	// recorded-pause gate reads it from the decoded envelope (I2 ruling, 2026-09-12).
	// omitempty keeps every unpaused project's payload byte-identical to before.
	OperatorPaused bool   `json:"operatorPaused,omitempty"`
	PauseReason    string `json:"pauseReason,omitempty"`
}

// EncodeProject wraps the head-state aggregate for the Temporal boundary, using the
// SAME canonical kind↔field slot table the substrate persistence codec uses
// (slotTable, slotcodec.go) so a Manager's envelope and the on-disk persistence never
// drift apart. Does NOT populate Research (see ProjectEnvelope doc) — a caller that
// needs the corpus in its envelope assigns `env.Research = &p.Research` itself after
// calling this.
func EncodeProject(p Project) (ProjectEnvelope, error) {
	out := ProjectEnvelope{ID: p.ID, Version: p.Version, Phase: p.Phase, Slots: map[ArtifactKind]SlotEnvelope{}}
	// Construction-fidelity sections (B8 follow-up): carried unconditionally when
	// present — nil maps / a zero policy stay structurally absent from the wire
	// (omitempty), so non-construction payloads are byte-identical to before.
	out.ActivityExecution = p.ActivityExecution
	out.ServiceContracts = p.ServiceContracts
	out.TestingState = p.TestingState
	out.UpstreamDefects = p.UpstreamDefects
	if p.PhaseArtifacts != nil && len(p.PhaseArtifacts.TestPlan) > 0 {
		digests, err := PlanHoleDigests(&p, slices.Sorted(maps.Keys(p.PhaseArtifacts.TestPlan)))
		if err != nil {
			return ProjectEnvelope{}, err
		}
		out.PlanHoleDigests = digests
	}
	out.ModuleDir = p.ModuleDir
	out.WorkspaceRepos = p.WorkspaceRepos
	out.Regenerate = p.Regenerate
	out.RuleWaivers = p.RuleWaivers
	out.OperatorPaused = p.OperatorPaused
	out.PauseReason = p.PauseReason
	if len(p.ReviewPolicy.GatedPhasesByType) != 0 || p.ReviewPolicy.Preset != nil {
		rp := p.ReviewPolicy
		out.ReviewPolicy = &rp
	}
	for _, e := range slotTable() {
		slot := *e.ptr(&p)
		if slot.Status == ReviewNone && slot.Model == nil {
			continue
		}
		me, err := EncodeModel(slot.Model)
		if err != nil {
			return ProjectEnvelope{}, err
		}
		out.Slots[e.kind] = SlotEnvelope{
			Status:          slot.Status,
			Notes:           slot.Notes,
			Model:           me,
			CritiqueVerdict: slot.CritiqueVerdict,
			CritiqueNotes:   slot.CritiqueNotes,
			ReviewThread:    slot.ReviewThread,
		}
	}
	return out, nil
}

// Decode reconstructs the head-state aggregate from its envelope.
func (e ProjectEnvelope) Decode() (Project, error) {
	p := Project{ID: e.ID, Version: e.Version, Phase: e.Phase, ReadThroughEnvelope: true}
	if e.Research != nil {
		p.Research = *e.Research
	}
	// Construction-fidelity sections (B8 follow-up): restored verbatim; absent keys
	// decode to nil/zero, exactly the pre-construction Project state.
	p.ActivityExecution = activityExecutionOrLegacy(e.ActivityExecution, e.LegacyActivityConstruction)
	p.ServiceContracts = e.ServiceContracts
	p.TestingState = e.TestingState
	p.PlanDigests = e.PlanHoleDigests
	p.UpstreamDefects = e.UpstreamDefects
	p.ModuleDir = e.ModuleDir
	p.WorkspaceRepos = e.WorkspaceRepos
	p.Regenerate = e.Regenerate
	p.RuleWaivers = e.RuleWaivers
	p.OperatorPaused = e.OperatorPaused
	p.PauseReason = e.PauseReason
	if e.ReviewPolicy != nil {
		p.ReviewPolicy = *e.ReviewPolicy
	}
	for kind, se := range e.Slots {
		var model ArtifactModel
		if se.Model.HasModel() {
			decoded, err := se.Model.Decode()
			if err != nil {
				return Project{}, err
			}
			model = decoded
		}
		slot, ok := slotPtr(&p, kind)
		if !ok {
			return Project{}, fmt.Errorf("decode project envelope: unknown kind ordinal %d", int(kind))
		}
		*slot = ArtifactSlot{
			Status:          se.Status,
			Model:           model,
			Notes:           se.Notes,
			CritiqueVerdict: se.CritiqueVerdict,
			CritiqueNotes:   se.CritiqueNotes,
			ReviewThread:    se.ReviewThread,
		}
	}
	return p, nil
}

// gitactivity.go holds the ADDITIVE per-activity git-forward Record* verbs
// (projectStateAccess.md §GIT-HEAD-STATE / GIT.2, D-PA-GIT, FROZEN 2026-06-12).
// They live on their own additive facet — NOT the core ProjectStateAccess interface. Each carries the Manager-threaded
// `cred RepoCredential` (REWORK.4), `expectedVersion` + `idempotencyKey`, and
// `activityID`, and routes through the identical applyMutation ref-CAS + dedup-first
// path with modeRequireExisting (OQ-mode RULED: the project row exists by Phase 3 —
// same mode as SetResearchInput; do NOT inherit the v1 no-ops' modeUpsert).
//
// The ONLY change vs the v1 no-op mutators is that the closure now UPSERTS
// p.ActivityGit[activityID] — a PARTIAL map update (mutate one key, leave the rest
// byte-identical), the load-bearing convergence invariant (GIT.4): two records for
// two DIFFERENT activities converge under ref-CAS rather than clobber.
//
// PROVIDER-OPACITY: the Manager threads the rail's opaque String() handles + a
// typed CICheckState in; this RA stores them verbatim. No provider lexeme; no edge
// to sourceControlAccess.

// GitActivityStatusAccess is the GENERATED service-contract interface
// (contract.gen.go, contract.gitActivityStatusAccess.schema.json) covering the
// §GIT-HEAD-STATE branch/CI/+1/merge verbs plus the started/completed
// construction-status verbs, as ONE 6-op contract. Kept off the core
// ProjectStateAccess (Phase-1/2) interface; the concrete GitStore satisfies it.

// Compile-time proof the concrete GitStore satisfies the generated git-status facet.
var _ GitActivityStatusAccess = (*GitStore)(nil)

// upsertActivity fetches (or initialises) the per-activity row, applies the supplied
// in-place mutation, stamps UpdatedAt with the server time the CALLER resolved (once, before
// the write, so an in-store re-apply after a lost ref-CAS is deterministic), and writes the
// SINGLE map key back.
// The map is lazily allocated. This is a PARTIAL map-key update (GIT.4): only the
// named key is touched; every other ActivityGit entry is left byte-identical, so two
// records on DIFFERENT activityIds converge under ref-CAS instead of clobbering.
func (s *GitStore) upsertActivity(p *Project, activityID string, now time.Time, mutate func(g *ActivityGitStatus)) {
	if p.ActivityGit == nil {
		p.ActivityGit = map[string]ActivityGitStatus{}
	}
	g := p.ActivityGit[activityID] // zero value on first touch — births the row
	g.ActivityID = activityID
	mutate(&g)
	g.UpdatedAt = now
	p.ActivityGit[activityID] = g
}

// RecordActivityBranchOpened upserts the per-activity git-status row with its
// branch (and, when carried, PR) coordinates. First touch also seeds CICheck to
// Pending; PR-side fields are never clobbered back to empty (see the in-body
// PR-tolerant-upsert note).
//
// ROW-SCOPED (FIX-006): it asserts no project version — see applyRowMutation.
func (s *GitStore) RecordActivityBranchOpened(rc fwra.Context, projectID ProjectID, activityID, branch, branchRef, prRef, crLabel string, isRevert bool, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if activityID == "" {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate.RecordActivityBranchOpened: empty activityID")
	}
	now := s.now()
	return s.applyRowMutation(rc.Context, "RecordActivityBranchOpened", projectID, cred, idempotencyKey, func(p *Project) error {
		first := true
		if p.ActivityGit != nil {
			_, first = p.ActivityGit[activityID]
			first = !first
		}
		s.upsertActivity(p, activityID, now, func(g *ActivityGitStatus) {
			g.BranchName = branch
			g.BranchRef = branchRef
			// PR-TOLERANT UPSERT: only overwrite the PR-side fields when the caller
			// carries them (the OpenPullRequest touch). A branch-only first touch leaves
			// a transient empty prRef that converges on the second call; never clobber a
			// previously-recorded prRef back to empty.
			if prRef != "" {
				g.PullRequestRef = prRef
			}
			if crLabel != "" {
				g.CRLabel = crLabel
			}
			if isRevert {
				g.IsRevert = true
			}
			if first {
				g.CICheck = CICheckPending
			}
		})
		return nil
	})
}

// RecordActivityCIObserved records the latest observed CI check state on the
// activity's git-status row.
//
// ROW-SCOPED (FIX-006): it asserts no project version — see applyRowMutation.
func (s *GitStore) RecordActivityCIObserved(rc fwra.Context, projectID ProjectID, activityID string, ci CICheckState, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if activityID == "" {
		return 0, fwra.New(fwra.ContractMisuse, "projectstate.RecordActivityCIObserved: empty activityID")
	}
	now := s.now()
	return s.applyRowMutation(rc.Context, "RecordActivityCIObserved", projectID, cred, idempotencyKey, func(p *Project) error {
		s.upsertActivity(p, activityID, now, func(g *ActivityGitStatus) {
			g.CICheck = ci
		})
		return nil
	})
}

// gitactivityconstruction.go holds the per-activity construction status Record* verbs.
// They mirror the gitactivity.go pattern exactly: modeRequireExisting, optimistic-version
// CAS via applyMutation, idempotency dedup via the in-repo ledger, and partial map-key
// upsert so two records for two DIFFERENT activities converge under ref-CAS (the GIT.4
// convergence invariant applies here too).
//
// RecordActivityStarted/RecordActivityCompleted are folded onto the SAME generated
// GitActivityStatusAccess contract as the gitactivity.go verbs (one 6-op component,
// contract.gitActivityStatusAccess.schema.json) — see gitactivity.go for the interface
// + its compile-time assertion.

// upsertActivityExecution fetches (or initialises) the per-activity execution row,
// applies the supplied in-place mutation, STAMPS THE PER-ACTIVITY VERSION, and writes the
// SINGLE map key back. The map is lazily allocated. This is a PARTIAL map-key update
// (mirrors upsertActivity in gitactivity.go — GIT.4): only the named key is touched; every
// other ActivityExecution entry is left byte-identical, so two records on DIFFERENT
// activityIds converge under ref-CAS instead of clobbering.
//
// THE VERSION IS STAMPED HERE, at the single write-back point, because that is the only
// place that can promise what ActivityExecution.Version claims: that EVERY transition on
// the row advances it. Two rails write these rows for the length of this wave — the
// retired facet's verbs and activityExecutionAccess's — and a counter only one of them
// stamped would be worse than none: a reader would see it stand still across a real write
// and conclude nothing had happened. withActivityVersion holds the same rule for the
// narrow transitions that do not birth a row.
//
// It stamps unconditionally rather than on a change, because a mutation that writes the
// same bytes is still a transition the other rail must not have interleaved with, and
// "did anything change" is not a question a map write-back can answer.
func upsertActivityExecution(p *Project, activityID string, mutate func(s *ActivityExecution)) {
	if p.ActivityExecution == nil {
		p.ActivityExecution = map[string]ActivityExecution{}
	}
	s := p.ActivityExecution[activityID] // zero value on first touch — births the row
	s.ActivityID = activityID
	mutate(&s)
	s.Version++
	p.ActivityExecution[activityID] = s
}

// gitactivitystatus.go holds the per-activity git-forward head-state types
// (projectStateAccess.md §GIT-HEAD-STATE, D-PA-GIT, FROZEN 2026-06-12). It is the
// durable mirror of what IPullRequestRail (sourceControlAccess) returns as the
// branch→PR→CI→+1→merge lifecycle advances per construction-network activity.
//
// PROVIDER-OPACITY is the load-bearing constraint: this RA stores the rail's
// opaque String() handles + a typed CI enum. It names no provider, parses no
// handle, and calls no other RA — the constructionManager (the only both-seam
// toucher) receives the opaque rail returns and threads them into the Record*
// verbs (gitactivity.go), exactly as it threads the resolved typed model into
// StageArtifactForReview. RA-never-calls-RA holds: there is no
// projectStateAccess → sourceControlAccess edge.

// CICheckState is the provider-neutral CI rollup the SPA renders (3 states),
// mirroring sourcecontrol.CheckState + the ux-mock CiStatus. A DUMB reflection of
// the Actions run — it NEVER gates any Approve control. (GIT.1)

// String returns the canonical name for the CI rollup state.
func (c CICheckState) String() string {
	switch c {
	case CICheckSuccess:
		return "Success"
	case CICheckFailure:
		return "Failure"
	case CICheckPending:
		return "Pending"
	}
	// Unreachable for the three defined CICheckState values above (the exhaustive
	// linter enforces that every real variant has its own case); kept as a
	// defensive fallback for an out-of-range ordinal.
	return "Pending"
}

// ActivityGitStatus is the per-activity git-forward head-state record (D-PA-GIT).
// One per construction-network activity, keyed by ActivityID — the durable mirror
// of what IPullRequestRail returns. PROVIDER-OPAQUE: every handle is the rail's
// opaque String() form; CICheck mirrors the rail's CheckState; NO provider lexeme
// is stored. (GIT.1)
//
// feedback_agent_friendly_typed_schemas: the key is ActivityID (a stable NAME, not
// a minted UUID); BranchRef/PullRequestRef are resolved by the rail and threaded
// through the Manager (this RA stores, never derives); the SPA's display #N AND
// clickable prUrl are derived/constructed AT READ from the opaque PullRequestRef +
// the per-project repo base the webClient holds (neither is a stored duplicate, and
// the repo-base construction keeps the head-state free of any provider host);
// UpdatedAt is server-resolved. prNumber-as-int and prUrl-as-string are
// deliberately NOT stored (derivable; the rail returns no url — OQ-3 RULED).

// ActivityID is the network activity id (D-CW, C-MST, I-UC1, cr-021-export…) —
// the map key (NAME-as-identity).

// BranchName is the per-activity branch (Manager-derived; provider-neutral,
// e.g. "activity/C-MST").

// BranchRef is the opaque BranchRef.String() (today a git ref; never parsed).

// PullRequestRef is the opaque PullRequestRef.String() (today a PR number; never
// parsed). The SPA constructs the clickable prUrl from THIS + the per-project repo
// base (OQ-3 RULED: no url stored — the rail returns none, and storing a
// github.com/owner/repo url would leak a provider host). Empty until the PR opens
// (branch-only first touch).

// CICheck is the last-observed CI rollup reflection (mirrors rail CheckState); a
// DUMB reflection, never a gate.

// ArchApproved is set once the human's architecture +1 was relayed (postReview
// Approve) — the ArchApprovedTag.

// Merged is set once the gated merge to main completed (MergeResult.Merged).

// CRLabel is the cr-NN change-request group label, "" when not a CR activity
// (GitRowMeta crLabel).

// IsRevert marks a PR that carries inverse commits (a revert PR) — op-concepts §15.

// UpdatedAt is the last Record* touch — SERVER-RESOLVED at commit, never
// caller-minted.

// ---- MissionStatement — ch. 5 business alignment ----

// Objective is a single numbered business objective in a MissionStatement.
// (projectStateAccess.md §3.5)

// MissionStatement is the typed artifact for ch. 5 business alignment.
// Vision is ONE terse sentence; Objectives are from the business perspective,
// numbered; Mission is expressed in components, not features.
// (projectStateAccess.md §3.5)

// ONE terse sentence
// business perspective only; numbered
// expressed in components, not features

// Kind implements ArtifactModel. (projectStateAccess.md §3.5)
func (m *MissionStatement) Kind() ArtifactKind { return KindMission }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (m *MissionStatement) isArtifactModel() {}

// NewMissionStatement constructs a MissionStatement after validating SHAPE only.
// Shape check: Vision must be non-empty. Semantic rules (e.g. objective count,
// wording) are enforced by artifactValidationEngine, not here.
// (projectStateAccess.md §3.5 "smart constructors enforce SHAPE only")
func NewMissionStatement(vision string, objectives []Objective, mission string) (*MissionStatement, error) {
	if vision == "" {
		return nil, errors.New("projectstate.NewMissionStatement: Vision must not be empty")
	}
	return &MissionStatement{
		Vision:     vision,
		Objectives: objectives,
		Mission:    mission,
	}, nil
}

// ---- Glossary — ch. 3 "What's in a Name" ----

// GlossaryItem is one entry in the system Glossary.
// Category aligns with the Four Questions: Who / What / How-activity / Where.
// (projectStateAccess.md §3.5)

// Who / What / How-activity / Where (the Four Questions), optional

// Glossary is the typed artifact for the system ubiquitous language per ch. 3.
// (projectStateAccess.md §3.5)

// Kind implements ArtifactModel. (projectStateAccess.md §3.5)
func (g *Glossary) Kind() ArtifactKind { return KindGlossary }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (g *Glossary) isArtifactModel() {}

// NewGlossary constructs a Glossary after validating SHAPE only.
// Shape checks: no item may have an empty Term or empty Definition.
// Semantic rules (completeness, Four-Question coverage) are enforced by
// artifactValidationEngine, not here.
// (projectStateAccess.md §3.5 "smart constructors enforce SHAPE only")
func NewGlossary(items []GlossaryItem) (*Glossary, error) {
	for i, item := range items {
		if item.Term == "" {
			return nil, fmt.Errorf("projectstate.NewGlossary: item at index %d has empty Term", i)
		}
		if item.Definition == "" {
			return nil, fmt.Errorf("projectstate.NewGlossary: item at index %d has empty Definition", i)
		}
	}
	return &Glossary{Items: items}, nil
}

// ---- Volatilities — ch. 2, the two axes ----

// Axis is the closed 2-set of volatility axes per ch. 2.
// (projectStateAccess.md §3.5)

// one customer over time
// all customers at one time

// Volatility is a single identified volatility with its axis and rationale.
// (projectStateAccess.md §3.5)

// bolded volatility name

// Volatilities is the typed artifact for the ch. 2 volatility analysis.
// Grouped by Axis on render via artifactRenderingAccess.
// (projectStateAccess.md §3.5)

// Kind implements ArtifactModel. (projectStateAccess.md §3.5)
func (v *Volatilities) Kind() ArtifactKind { return KindVolatilities }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (v *Volatilities) isArtifactModel() {}

// ---- CoreUseCases — ch. 4 ----

// UseCaseDecision pairs a UseCase with its inclusion/exclusion rationale.
// RejectionReason is empty when the use case is core; it carries the reason
// when the use case was evaluated and rejected as a permutation.
// (projectStateAccess.md §3.5)

// "" when core; reason when rejected as a permutation

// CoreUseCases is the slot-level typed artifact for the ch. 4 core use-case
// selection. It holds the raw list and the core selection.
//
// Constraint (enforced by artifactValidationEngine, not here): a CoreUseCases
// collection must hold 2–6 UseCase values with Classification==ClassCore.
// (projectStateAccess.md §3.5)

// Kind implements ArtifactModel. (projectStateAccess.md §3.5)
func (c *CoreUseCases) Kind() ArtifactKind { return KindCoreUseCases }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (c *CoreUseCases) isArtifactModel() {}

// ---- DeploymentOperationsModel — operational concepts (Wave-2 typed model) ----

// DeliveryStyle is the closed set of system delivery styles. The set of deployment
// environments is DERIVED from it (test is always present): cloud→{cloud,test},
// local→{local,test}, both→{cloud,local,test}. (spec-2026-06-03 Decision 4)

// DeploymentProfile is the closed set of deployment environment profiles.
// (spec-2026-06-03 Decision 4)

// DeployContainer is a deployable unit (C4 Container) packaging System Components by name.

// System Component NAMES

// ContainerInstance instances a declared DeployContainer inside a node. Its Key
// is the INSTANCE's identity, distinct from ContainerKey (which container is
// instanced): one container may legitimately be instanced in more than one node
// — a single-page application is both delivered by the web server and executed
// in the browser — and those two instances are distinct edge endpoints.

// InfrastructureNode is a C4 deployment infrastructure node (e.g. a load balancer,
// firewall, or managed service) that does not itself host a DeployContainer.

// SoftwareSystemInstance is a C4 external software system instance placed inside a
// deployment node (e.g. a third-party SaaS dependency).

// ContainerSurface values — how a container is CONSUMED. The three human-facing
// surfaces plus AgentHarness are the "frontend" set DEP-FRONTEND-PRESENT
// requires; SurfaceService is the back-end default, which is what a document
// authored before the field existed decodes to.
const (
	SurfaceSPA          ContainerSurface = "spa"
	SurfaceMobile       ContainerSurface = "mobile"
	SurfaceAgentHarness ContainerSurface = "agentHarness"
	SurfaceCLI          ContainerSurface = "cli"
	SurfaceService      ContainerSurface = "service"
)

// ElementRole values — what an infrastructure node or external software system
// DOES. Typed so the deployment rules can find the edge gateway and the identity
// provider structurally rather than by string-matching whatever name the drafting
// agent chose. RoleOther is the default.
const (
	RoleGateway          ElementRole = "gateway"
	RoleIdentityProvider ElementRole = "identityProvider"
	RoleDatabase         ElementRole = "database"
	RoleObjectStore      ElementRole = "objectStore"
	RoleMessaging        ElementRole = "messaging"
	RoleObservability    ElementRole = "observability"
	RoleAgentHarness     ElementRole = "agentHarness"
	RoleSourceControl    ElementRole = "sourceControl"
	RolePaymentGateway   ElementRole = "paymentGateway"
	RoleOther            ElementRole = "other"
)

// DeploymentNode is nestable: cluster → namespace → instance.
//
// Key is the node's identity within its environment — the handle a
// DeploymentRelationship addresses. Every deployment element carries one; the
// node's is declared here rather than in the schema because DeploymentNode is
// self-referential (Children []DeploymentNode) and so is hand-held rather than
// emitted by modelgen.
type DeploymentNode struct {
	Key                     string                   `json:"key"`
	Name                    string                   `json:"name"`
	Technology              string                   `json:"technology"`
	Description             string                   `json:"description"`
	Instances               int                      `json:"instances"`
	Tags                    []string                 `json:"tags"`
	Children                []DeploymentNode         `json:"children"`
	InfrastructureNodes     []InfrastructureNode     `json:"infrastructureNodes"`
	ContainerInstances      []ContainerInstance      `json:"containerInstances"`
	SoftwareSystemInstances []SoftwareSystemInstance `json:"softwareSystemInstances"`
}

// DeploymentEnvironment is the set of nodes for one DeploymentProfile.

// DeploymentTopology is the typed deployment model carried by OperationalConcepts.
// The deployed component graph is identical across profiles (instances swapped at
// the durable-execution / client-transport / git seams); enforced by the
// artifactValidationEngine's DEP-* predicates, not here.

// DeploymentOperationsModel is the typed artifact for the operational-concepts slot
// (Wave-2: the former OperationalConcepts/decisions[] shape is replaced by the typed
// deployment-operations model — deployment scenario, construction venue, review-policy
// ref, scaling/infra blocks, trust summaries, and the deployment topology).

// Kind implements ArtifactModel.
func (o *DeploymentOperationsModel) Kind() ArtifactKind { return KindOperationalConcepts }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (o *DeploymentOperationsModel) isArtifactModel() {}

// ---- StandardCheck — App C design-standard walk ----

// CheckStatus is the outcome of a single App C design-standard item.
// (projectStateAccess.md §3.5)

// item passes the guideline
// item waived with written justification
// item fails

// CheckItem is one row of the App C design-standard walk.
// Justification is required when Status == CheckWaived.
// (projectStateAccess.md §3.5)

// App C section, e.g. "§3.4"

// required when CheckWaived

// StandardCheck is the typed artifact for the App C design-standard walk.
// (projectStateAccess.md §3.5)

// Kind implements ArtifactModel. (projectStateAccess.md §3.5)
func (s *StandardCheck) Kind() ArtifactKind { return KindStandardCheck }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (s *StandardCheck) isArtifactModel() {}

// ---- ScrubbedRequirements — OQ-2 (artifactValidationEngine.md) ----

// Requirement is a single scrubbed requirement item.
// (artifactValidationEngine.md OQ-2; projectStateAccess.md KindScrubbedRequirements)

// ScrubbedRequirements is the typed artifact holding the set of scrubbed
// requirements that the validation Engine cross-references.
// (artifactValidationEngine.md OQ-2; identity.go KindScrubbedRequirements)

// Kind implements ArtifactModel. (identity.go KindScrubbedRequirements)
func (r *ScrubbedRequirements) Kind() ArtifactKind { return KindScrubbedRequirements }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (r *ScrubbedRequirements) isArtifactModel() {}

// Phase-2 typed artifact models — the head-state slot models the projectDesignManager
// co-authors in Phase 2 (projectStateAccess.md §3.6, projectDesignManager.md §3).
//
// These are the STORED slot models (each implements ArtifactModel, routed to its
// named slot by Kind()). They are distinct from the transient assembled-option value
// types in estimation.go (ProjectOption et al.) that the Manager feeds the Engines.
//
// Grammar is intentionally lean-but-real: enough to assemble the four ProjectOptions
// (from PlanningAssumptions + ActivityList + Network + the per-option Solution) and
// to join the three Engine outputs into the SDP-review rows. Fields are additive.
//
// Each model keeps the pointer-receiver KindXxx + isArtifactModel() convention used
// by every other model in this package (system.go, models_phase1.go).

// PlanningAssumptions holds the Phase-2 planning assumptions artifact: the resources,
// calendar, infrastructure, declared usage, and settlement terms the project network
// and the SDP-review estimates are built on. (projectStateAccess.md §3.6)

// named staff/resources available
// working days/week (5 normal, 2 moonlight, …)

// Kind implements ArtifactModel.
func (p *PlanningAssumptions) Kind() ArtifactKind { return KindPlanningAssumptions }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (p *PlanningAssumptions) isArtifactModel() {}

// ActivityItem is one activity in the activity list — effort in 5-day quanta, its
// worker class, whether it is coding (vs noncoding/integration), and its Fibonacci
// risk bucket.
type ActivityItem struct {
	Name        string  `json:"name"`
	EffortDays  float64 `json:"effortDays"`
	WorkerClass string  `json:"workerClass"`
	Coding      bool    `json:"coding"`
	RiskBucket  int     `json:"riskBucket"` // 1,2,3,5,8,13 (Fibonacci)
	// Title is the human-readable activity description (e.g. "Build Web Client") —
	// additive, omitempty for back-compat with documents that pre-date it. Name stays
	// the network id (the load-bearing dependency/head-state key); Title is display-only.
	Title string `json:"title,omitempty"`
	// ComponentID names the committed System component (systemDesign Components[].id)
	// this activity builds. AUTHORED at Phase-2 draft time — never derived by matching.
	// Its PRESENCE declares the activity STRUCTURAL (Löwy ch.13 Table 13-1, one per
	// architecture component); its absence declares it nonstructural (Table 13-2:
	// harnesses, base services) or noncoding. When present it must resolve to a
	// committed component. A noncoding provisioning activity (R-*) may name the
	// Resource component it provisions.
	ComponentID string `json:"componentId,omitempty"`
	// Surface is the Client's own surface choice (Component.surface), carried by the derivation.
	// web and mcpApp put the activity on the frontend lifecycle; rest and mcpTools are generated
	// machine clients, which walk the machineClient lifecycle: it binds a test plan and proves it
	// through this client. Empty for an activity that builds no Client.
	Surface Surface `json:"surface,omitempty"`
}

// ActivityList holds the Phase-2 activity list artifact — the coding + noncoding
// activities in 5-day quanta. (projectStateAccess.md §3.6)

// Kind implements ArtifactModel.
func (a *ActivityList) Kind() ArtifactKind { return KindActivityList }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (a *ActivityList) isArtifactModel() {}

// NetworkDependency declares that one activity depends on a set of predecessors.

// Network holds the Phase-2 project network artifact — the activity dependencies and
// the computed critical path (the activity names on it). (projectStateAccess.md §3.6)
//
// STORED vs COMPUTE-AT-READ (2026-06-19, founder gate — move CPM compute server-side;
// corrected 2026-09-12 — DERIVED, not authored, per the Table 11-1 activity derivation):
//   - Dependencies, CriticalPath, and each milestone's id/dependsOn are STORED on disk
//     but DERIVED — materializeNetwork (projectdesign Manager) renders them from the
//     committed System on every co-author round, so the SPA/drafting agent never
//     invents them and any authored value for them is discarded, not merged. Only each
//     milestone's Name and Public are genuinely AUTHORED: the drafting agent supplies
//     them and materializeNetwork carries them across by milestone id (refusing to
//     materialize a derived milestone that arrives with no Name).
//   - Computed, Summary are the COMPUTE-AT-READ block the projectManager populates by
//     running constructionEstimationEngine.ComputeNetwork over (Dependencies ×
//     ActivityList) on every read. They are `omitempty` so the stored document on
//     disk never carries them — they exist only on the wire the SPA reads. The web
//     client's former client-side CPM (toNetworkView) is RETIRED in favour of these.
type Network struct {
	// --- STORED inputs (stored on disk; DERIVED, not authored — see above) ---
	Dependencies []NetworkDependency `json:"dependencies"`
	// CriticalPath, for a DERIVED network (Task 10b, 2026-08-09), is written as the
	// alphabetically-sorted SET of zero-float activity names from a ComputeNetwork
	// solve over the derivation — not an ORDERED path through the graph, despite the
	// field name. Do not read adjacency or sequence into its element order.
	CriticalPath []string `json:"criticalPath"` // activity names on the critical path
	// Milestones are the zero-duration event nodes (M0–M5 + N-DOGFOOD): id and
	// dependsOn are DERIVED (materializeNetwork renders the milestone set and its
	// fan-in from the committed System); Name and Public are the only AUTHORED fields,
	// carried across by milestone id. OnCriticalPath + EventTime are computed at read.
	// omitempty so a network with none round-trips unchanged.
	Milestones []NetworkMilestone `json:"milestones,omitempty"`

	// --- COMPUTED block (compute-at-read; absent on disk, present on the wire) ---
	// Computed is the per-activity CPM result, keyed by activity id. Populated only by
	// the projectManager's compute-at-read pass; nil/absent in the stored document.
	Computed map[string]NetworkNodeCompute `json:"computed,omitempty"`
	// Summary is the project-level CPM roll-up. Populated only at read; nil on disk.
	Summary *NetworkSummary `json:"summary,omitempty"`
}

// NetworkMilestone is one zero-duration event node on the project network (M0–M5 +
// N-DOGFOOD). Id and DependsOn are DERIVED (materializeNetwork renders the milestone set
// and its fan-in from the committed System); Name and Public are the only AUTHORED
// fields, carried across from the draft by milestone id — see projectdesign's
// materializeNetwork, which refuses to materialize a derived milestone with no matching
// authored Name. OnCriticalPath and EventTime are COMPUTED at read (EventTime = max
// predecessor earliest-finish; a milestone with no predecessors has EventTime 0 — the
// project-start gate). Milestones are EXCLUDED from the risk decomposition (they carry
// no effort and no risk bucket).
type NetworkMilestone struct {
	// --- DERIVED (the milestone set, rendered from the committed System) ---
	ID string `json:"id"`
	// --- AUTHORED (carried across from the draft by milestone id) ---
	Name   string `json:"name"`
	Public bool   `json:"public"` // a demo-to-management gate vs an internal hurdle
	// --- DERIVED (the fan-in, rendered from the committed System) ---
	DependsOn []string `json:"dependsOn,omitempty"` // predecessor activity ids (the fan-in)
	// --- COMPUTED at read ---
	// POINTERS (not bare bool/float64) so they are ABSENT on the authored on-disk document
	// — a stored milestone carries only id/name/public/dependsOn; a bare bool/float64 would
	// persist a misleading onCriticalPath:false / eventTime:0. The compute-at-read pass
	// sets them non-nil, so they are ALWAYS emitted on the wire (even a computed false / 0),
	// which a bare-type omitempty would wrongly drop. This keeps the authored↔computed split
	// faithful on BOTH the disk and the wire.
	OnCriticalPath *bool    `json:"onCriticalPath,omitempty"`
	EventTime      *float64 `json:"eventTime,omitempty"` // sim-days; = max predecessor earliestFinish (0 with no preds)
}

// NetworkNodeCompute is the per-activity CPM result the compute-at-read pass derives
// for one dependency-graph node. It mirrors the figures the retired client-side
// toNetworkView produced, now authoritative and server-computed.

// off-CP but within the near-critical float band
// float-criticality band: critical|red|yellow|green
// topological depth (longest-path layer) for the swimlane layout

// NetworkSummary is the project-level CPM roll-up the SPA renders above the graph.

// project duration = longest path
// count of on-CP activities (not the CP day-sum)
// = TotalDurationDays (the longest path is the CP length)
// the loosest slack across all nodes
// off-CP nodes inside the near-critical band

// Kind implements ArtifactModel.
func (n *Network) Kind() ArtifactKind { return KindNetwork }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (n *Network) isArtifactModel() {}

// Solution holds one Phase-2 solution-option artifact — the option's defining knobs
// (staffing cap, calendar, worker-class rates, optional schedule buffer). Duration,
// cost, and risk are NOT stored here: they are computed by the estimate Engines from
// the assembled ProjectOption and joined into the SDP review.
//
// The four solution slots (NormalSolution, DecompressedSolution, SubcriticalSolution,
// CompressedSolution) are the SAME struct distinguished by SlotKind, so the generic
// stageArtifactForReview routing works for all four without a type switch.
// (projectStateAccess.md §3.2 §3.6)

// one of the four KindXxxSolution

// build cost per person-day, by worker class
// schedule buffer (decompressed-normal); 0 otherwise

// NewSolution constructs a Solution for the given slot kind. slotKind must be one of
// the four KindXxxSolution constants.
func NewSolution(slotKind ArtifactKind) *Solution {
	return &Solution{SlotKind: slotKind}
}

// Kind implements ArtifactModel. Returns SlotKind so the generic
// stageArtifactForReview verb can route all four solution slots without a type
// switch. (projectStateAccess.md §3.6 "kind tag")
func (s *Solution) Kind() ArtifactKind { return s.SlotKind }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (s *Solution) isArtifactModel() {}

// RiskRow is the per-option risk decomposition (criticality + activity risk →
// composite) used in the SDP-review time-risk curve.

// RiskModel holds the Phase-2 risk model artifact — the per-option criticality +
// activity risk decomposition. (projectStateAccess.md §3.6)

// Kind implements ArtifactModel.
func (r *RiskModel) Kind() ArtifactKind { return KindRiskModel }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (r *RiskModel) isArtifactModel() {}

// SdpOptionRow is one row of the SDP-review options table — the JOIN of the three
// Engine outputs for one option, flattened to plain values (the Manager joins the
// Engine value objects; this slot model never imports the Engine output types, which
// would be an upward dependency).

// estimationEngine: construction-side duration
// estimationEngine: construction-side build cost
// estimationEngine: composite construction risk
// operationEstimationEngine: operation cost at declared load
// operationEstimationEngine: payout(+)/shortfall(-) forecast

// SdpReview holds the Phase-2 SDP review artifact — the options table (the four joined
// rows) plus the architect's recommendation. This is the model surfaced at the
// option-commitment gate. (projectStateAccess.md §3.6, projectDesignManager.md §6.3)

// the option the assembly recommends

// Kind implements ArtifactModel.
func (s *SdpReview) Kind() ArtifactKind { return KindSdpReview }

// isArtifactModel seals the ArtifactModel sum to this package's models.
func (s *SdpReview) isArtifactModel() {}

// Layer is the closed, ordered layer set per ch. 3 of The Method.
// Manager and Engine share the "Business Logic" rank: a Manager→Engine edge is
// DOWNWARD, not sideways. (projectStateAccess.md §3.3)

// rank 0
// rank 1  (Business Logic)
// rank 1  (Business Logic) — same rank as Manager
// rank 2
// rank 3
// utilities bar — spans all ranks, callable by anyone

// Rank collapses Manager+Engine so legality predicates treat M→E as downward.
// Returns -1 for Utility (rank-less, excluded from up/down legality checks).
// (projectStateAccess.md §3.3)
func (l Layer) Rank() int {
	switch l {
	case LayerClient:
		return 0
	case LayerManager, LayerEngine:
		return 1
	case LayerResourceAccess:
		return 2
	case LayerResource:
		return 3
	case LayerUtility:
		// Rank-less by design (spans all ranks) — same as the default below.
		return -1
	default:
		return -1 // Utility: rank-less, excluded from up/down legality
	}
}

// ComponentKind is the closed component taxonomy per ch. 3 of The Method.
// Naming conventions and distinguishing attributes are documented as invariants;
// the legality predicates enforcing them live in artifactValidationEngine.
// (projectStateAccess.md §3.3)

// <Noun>Client; a transport entry point
// <Noun>Manager; encapsulates a workflow volatility; "almost expendable"
// <Gerund>Engine; encapsulates an activity volatility; NO I/O
// <Noun>Access; encapsulates a Resource; ops are atomic business verbs
// a physical store / queue / external system
// passes the cappuccino-machine test

// Component is a node in the System static architecture model.
// (projectStateAccess.md §3.3)

// server-assigned Slug(Name); not LLM-authored
// e.g. "ProjectStateAccess"; naming rule per Kind (see below)

// must be the canonical Layer for Kind (checked by NewSystem)
// the volatility this component owns (Manager/Engine/RA); "" for Resource/Utility
// AtomicBusinessVerbs is an ATTRIBUTE OF A RESOURCEACCESS, not a component kind.
// Non-empty only when Kind == CompResourceAccess; lists the verb names.

// CanonicalLayer returns the canonical Layer for a ComponentKind. It is the
// single source of truth for the Kind→Layer derivation: NewSystem uses it to
// enforce the shape invariant, and the systemDesign finalize pass uses it to
// DERIVE Component.Layer server-side (the LLM never emits a layer — it is 100%
// derivable from Kind). (projectStateAccess.md §3.3)
func CanonicalLayer(k ComponentKind) Layer { return canonicalLayer(k) }

// canonicalLayer returns the canonical Layer for a ComponentKind.
// Used by NewSystem to enforce the shape invariant that a component's Layer
// matches its Kind. (projectStateAccess.md §3.3 "NewSystem validates … canonical layer")
func canonicalLayer(k ComponentKind) Layer {
	switch k {
	case CompClient:
		return LayerClient
	case CompManager:
		return LayerManager
	case CompEngine:
		return LayerEngine
	case CompResourceAccess:
		return LayerResourceAccess
	case CompResource:
		return LayerResource
	case CompUtility:
		// The zero value — same as the default below.
		return LayerUtility
	default:
		return LayerUtility
	}
}

// CallMode is the closed edge-mode set. (projectStateAccess.md §3.3)

// synchronous, in-process method call
// queued (the closed-layer M→M sideways exception)
// event / pub-sub (only Clients & Managers may publish/subscribe)

// Relationship is a directed edge between two Components in the System model.
// (projectStateAccess.md §3.3)

// destination-layer vocabulary (STRUCTURIZR-CONVENTIONS "Edge-label conventions")

// DynamicView is one call-chain realization per use case (ch. 4): STEP-KEYED, one
// CallStep per realized activity node (Grammar B ActivityNode.ID), each step naming
// the Relationship calls dispatched at that node. Participants are DERIVED from the
// steps' call endpoints — there is no separate participants list; each endpoint
// resolves to either a Component.ID or an Actor.ID owned by the view's use case.
// Maps 1:1 to a Structurizr dynamic view on render via artifactRenderingAccess.
// (projectStateAccess.md §3.3)

// links to a UseCase (Grammar B)
// stable view key, e.g. "uc1-coauthor-method-artifact"

// CallStep.ActivityNodeID; CallStep.Calls Mode ∈ {CallSync, CallQueued}; ordered

// ParticipantIDs (the derived-participants helper over Steps/Calls) was RETIRED
// 2026-07-30 (callchain-realization Task 6) along with its sole caller,
// systemdesign's dvChainFindings (DV-CHAIN-CONNECTED) — the rule moved to platform
// methodcheck as CC-PATH-CONNECTED, which derives participants itself.

// System is the canonical typed static-architecture model (Grammar A, ch. 3/4).
// The .dsl/Structurizr text is a rendering produced by artifactRenderingAccess from
// this model — never stored separately, never the source of truth.
// (projectStateAccess.md §3.3)

// Kind implements ArtifactModel. (projectStateAccess.md §3.3)
func (s *System) Kind() ArtifactKind { return KindSystem }

// isArtifactModel seals the ArtifactModel sum to this package's models.
// (projectStateAccess.md §3.1)
func (s *System) isArtifactModel() {}

// NewSystem constructs a System after validating SHAPE only (not semantic legality).
// Shape checks (projectStateAccess.md §3.3):
//   - each Component.Name must be non-empty
//   - each Component.Layer must be the canonical Layer for its Kind
//     (Client→LayerClient, Manager→LayerManager, Engine→LayerEngine,
//     ResourceAccess→LayerResourceAccess, Resource→LayerResource, Utility→LayerUtility)
//
// Semantic legality (no calling up, no sideways except queued M→M, no layer-skipping,
// pub/sub origin/destination rules, the 12 Design Don'ts, cardinality) are predicates
// in artifactValidationEngine — NOT enforced here.
func NewSystem(components []Component, relationships []Relationship, dynamicViews []DynamicView) (*System, error) {
	for _, c := range components {
		if c.Name == "" {
			return nil, errors.New("projectstate.NewSystem: component Name must not be empty")
		}
		canonical := canonicalLayer(c.Kind)
		if c.Layer != canonical {
			return nil, errors.New("projectstate.NewSystem: component " + c.Name + " has Layer inconsistent with its Kind")
		}
	}
	return &System{
		Components:    components,
		Relationships: relationships,
		DynamicViews:  dynamicViews,
	}, nil
}

// Trigger is the closed 3-set of use-case trigger kinds per ch. 4.
// (projectStateAccess.md §3.4)

// a Client-initiated request
// a scheduled/timer tick
// an inbound bus/queue message

// Classification distinguishes Core from NonCore use cases per ch. 4.
// NO UML include/extend/generalize — the book does not use them.
// (projectStateAccess.md §3.4)

// use VariationOf to link to the core UC it permutes

// ActivityNodeKind is the closed node set the book enumerates plus UML-general
// nodes admitted for repo use and tagged as such. (projectStateAccess.md §3.4)

// ---- book-enumerated (ch. 4 / App C 1c) ----

// a step / action
// guarded outgoing edges

// a.k.a. Partition; Name = role, optional link to actor/component

// ---- UML-general, NOT book-enumerated (admitted for repo use, TAGGED) ----
// UML-general
// UML-general
// UML-general
// UML-general
// UML-general, a UML time event (an elapsed-timer entry point)
// UML-general, a UML accept-event action (a bus/queue-message entry point)
// UML-general, a UML send-signal action: a REPLY — the system tells the linked actor
//   something here. LinkedActorID names the receiving actor; the label names the event,
//   never its content (test-plan redesign §4.1: diagrams carry sequencing only, so there
//   is no objectNode kind and no observed state on any node)

// BookEnumerated reports whether a node kind is in the book's closed set (vs UML-general).
// WARNING: the iota ordering is load-bearing — book-enumerated node kinds must be
// declared before NodeNote; do not insert non-book nodes before it. NodeTimeEvent and
// NodeAcceptEvent are appended AFTER NodeInterruptEdge and are, like it, UML-general
// (NOT book-enumerated); k <= NodeNote already excludes them, so no change to the
// comparison itself is needed.
// (projectStateAccess.md §3.4)
func (k ActivityNodeKind) BookEnumerated() bool { return k <= NodeNote }

// ActivityNode is a node in an ActivityDiagram.
//
// NAME-AS-IDENTITY (2026-06-04): ID is a server-assigned SLUG of the node Label
// (or a positional fallback for unlabeled structural nodes), NOT a UUID and NOT
// LLM-authored. ActivityEdge.From/To carry this same slug. LinkedActorID is a
// NAME-slug reference (the linked Actor's role-slug) resolved server-side from
// the name the LLM emitted.
// (projectStateAccess.md §3.4)
//
// DecidedBy (rollout rulings 2026-07-31): optional, legal ONLY on decision/switch
// kinds — who resolves the branch. Resolves endpoint-style, like a call endpoint:
// a Component.ID or the owning use case's Actor.ID. Illegal placement (any other
// kind) or a value resolving to neither is CC-DECIDED-BY (methodcheck/designhealth,
// not enforced by this write-path shape validator — see requireActivityNodes).
//
// A node carries sequencing only (test-plan redesign §4.1): no observed state and no
// note anchor. The strict codec refuses inState and anchor as unknown fields.
type ActivityNode struct {
	ID    string           `json:"id"`
	Kind  ActivityNodeKind `json:"kind"`
	Label string           `json:"label"`
	// For NodeSwimLane: the role name and an optional link to an actor.
	RoleName      string  `json:"roleName"`
	LinkedActorID *string `json:"linkedActorId"`
	// DecidedBy: see doc comment above.
	DecidedBy *string `json:"decidedBy,omitempty"`
}

// UnmarshalJSON strictly decodes a diagram node: a field the node does not declare is refused,
// not dropped. A slot model decodes through plain json.Unmarshal, so without this the removed
// inState and anchor (and any stale field) would vanish silently on read and the next write
// would erase them — a tolerant decode the sequencing-only cut forbids (§4.2).
func (n *ActivityNode) UnmarshalJSON(raw []byte) error {
	type plain ActivityNode
	var v plain
	if err := decodeStrictJSON(raw, &v); err != nil {
		return fmt.Errorf("activity node: %w", err)
	}
	*n = ActivityNode(v)
	return nil
}

// EdgeKind is the closed set of activity-edge kinds. (projectStateAccess.md §3.4)

// plain control flow
// outgoing edge of a Decision; Guard non-empty

// ActivityEdge is a directed edge in an ActivityDiagram.
// (projectStateAccess.md §3.4)

// an ActivityNode.ID (node-label slug)
// an ActivityNode.ID (node-label slug)

// non-empty only for EdgeGuardedFlow

// ActivityDiagram is the activity-diagram model for a UseCase that has nested
// conditions (App C 1c). Required when the use case's flow contains a NodeDecision;
// that rule is enforced by artifactValidationEngine, not here.
// (projectStateAccess.md §3.4)

// Actor is a participant role in a UseCase per ch. 4 (the "Who" of the Four Questions).
// (projectStateAccess.md §3.4)

// server-assigned Slug(Role); not LLM-authored
// the role/actor name

// UseCase is the canonical typed use-case model (Grammar B, ch. 4).
// UseCase and ActivityDiagram are PLAIN VALUE TYPES — they do NOT implement
// ArtifactModel. The slot-level model CoreUseCases (defined in Task 3) holds a
// collection of UseCaseDecision values and implements ArtifactModel with KindCoreUseCases.
//
// Constraints (enforced by artifactValidationEngine, not here):
//   - a CoreUseCases collection must hold 2–6 UseCase values with Classification==ClassCore
//   - any UseCase whose flow contains a NodeDecision must have a non-nil Activity
//
// (projectStateAccess.md §3.4)
type UseCase struct {
	ID             UseCaseID        `json:"id"`   // server-assigned Slug(Name); not LLM-authored
	Name           string           `json:"name"` // the human-readable identity
	Actors         []Actor          `json:"actors"`
	Trigger        Trigger          `json:"trigger"`
	Classification Classification   `json:"classification"`
	VariationOf    *UseCaseID       `json:"variationOf"` // the core UC's id (Slug of its name); set when ClassNonCore
	Activity       *ActivityDiagram `json:"activity"`    // required when the use case has nested conditions (App C 1c)
}

// NewUseCase validates SHAPE only and returns a copy of the UseCase if valid.
// Shape check: Name must be non-empty.
// The "NodeDecision ⇒ non-nil Activity" rule is a SEMANTIC constraint enforced by
// artifactValidationEngine, NOT here.
// (projectStateAccess.md §3.3 "smart constructors enforce SHAPE only")
func NewUseCase(uc UseCase) (*UseCase, error) {
	if uc.Name == "" {
		return nil, errors.New("projectstate.NewUseCase: Name must not be empty")
	}
	out := uc
	return &out, nil
}

// FinalizeDraftModel is the NAME→ID finalize pass for agent-authored draft models
// (founder decision 2026-06-04, name-as-identity): the drafting agent identifies
// every entity by its human-readable name and NEVER emits an id; the server assigns
// the stable slug identities. This pass was documented on the model types
// ("server-assigned Slug(...); not LLM-authored") but lost in the move to the
// agent-rail draft path — putDraftModel decoded strictly and staged verbatim, so
// committed CoreUseCases carried raw names as use-case ids and EMPTY actor ids,
// which no downstream System realization could ever root a chain on (todomvc bench
// run-20260812T012915Z: the architect proved no legal System exists against such a
// predecessor and could only STOP). Call it on the decoded model before staging.
//
// Idempotent: Slug is a fixed point on its own output, and an already-normalized
// reference re-resolves to itself. Kinds without identity assignment pass through.
func FinalizeDraftModel(model ArtifactModel) error {
	switch m := model.(type) {
	case *CoreUseCases:
		return finalizeCoreUseCasesIdentities(m)
	case *System:
		finalizeSystemContractKeys(m)
	}
	return nil
}

// ContractKeyFor is the ONE derivation of a component's contract key: the name its
// service contract is filed under in .serviceContracts. It is lowerCamel(c.ID) — the
// first kebab segment as is, each later segment with its first rune upper-cased
// ("billing-engine" → "billingEngine") — for every component that is not a Resource,
// and none ("", false) for a Resource, which is provisioned and never contracted.
//
// The key NAMES where the contract is filed; it does not claim that one exists — that
// is .serviceContracts[key]'s presence, which every reader already judges (FIX-007: the
// key used to mark "owns a recorded contract", while recording the contract required
// the key, so a fresh project could never record one). It is defined over a slug id
// only; the identity gate (ValidateModelIdentities) refuses any other id at draft time.
func ContractKeyFor(c Component) (string, bool) {
	if c.Kind == CompResource {
		return "", false
	}
	parts := strings.Split(c.ID, "-")
	for i := 1; i < len(parts); i++ {
		if parts[i] == "" {
			continue
		}
		r, size := utf8.DecodeRuneInString(parts[i])
		parts[i] = string(unicode.ToUpper(r)) + parts[i][size:]
	}
	return strings.Join(parts, ""), true
}

// finalizeSystemContractKeys stamps every component's ContractKey from ContractKeyFor
// (nil for a Resource), overwriting any drafted value: the key is derived from the
// identity, so — like UseCase.ID — the server assigns it and never takes the agent's.
func finalizeSystemContractKeys(s *System) {
	for i := range s.Components {
		c := &s.Components[i]
		c.ContractKey = nil
		if key, ok := ContractKeyFor(*c); ok && c.ID != "" {
			c.ContractKey = &key
		}
	}
}

// systemContractKeyProblems is the read-back invariant over a stored System: every
// non-Resource component carries exactly ContractKeyFor's key and a Resource carries
// none. Every offender is reported. It is the codec's half of the stamp
// FinalizeDraftModel applies on the write path, so a writer that bypasses Finalize (a
// hand edit, a future server-side System writer) is refused at the next read.
func systemContractKeyProblems(s *System) []string {
	var problems []string
	for _, c := range s.Components {
		want, keyed := ContractKeyFor(c)
		switch {
		case !keyed && c.ContractKey != nil:
			problems = append(problems, fmt.Sprintf("component %q is a Resource but carries contractKey %q — a Resource is provisioned, it has no service contract", c.ID, *c.ContractKey))
		case keyed && (c.ContractKey == nil || *c.ContractKey == ""):
			problems = append(problems, fmt.Sprintf("component %q has no contractKey, want %q", c.ID, want))
		case keyed && *c.ContractKey != want:
			problems = append(problems, fmt.Sprintf("component %q has contractKey %q, want %q", c.ID, *c.ContractKey, want))
		}
	}
	return problems
}

// requireSystemContractKeys is the contract-key invariant as one error, shared by the
// read-back codec (decodeSlotsMap) and the stage writes (requireStagedModel) so the two
// refuse exactly the same Systems: nil for any other model kind.
func requireSystemContractKeys(model ArtifactModel) error {
	sys, ok := model.(*System)
	if !ok || sys == nil {
		return nil
	}
	problems := systemContractKeyProblems(sys)
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%d component contractKey(s) off the server derivation (lowerCamel(id) for every non-Resource component, none for a Resource; FinalizeDraftModel stamps it):\n  - %s",
		len(problems), strings.Join(problems, "\n  - "))
}

// finalizeCoreUseCasesIdentities assigns UseCase.ID = Slug(Name), Actor.ID =
// Slug(Role), re-points VariationOf (authored as the core use case's NAME) at the
// slug, and re-anchors the two actor-referencing node fields (LinkedActorID lane
// links; DecidedBy when it names an actor rather than a component) onto the
// normalized actor ids so the document stays internally consistent.
func finalizeCoreUseCasesIdentities(c *CoreUseCases) error {
	for i := range c.Decisions {
		uc := &c.Decisions[i].UseCase
		id := Slug(uc.Name)
		if id == "" {
			return fmt.Errorf("projectstate.FinalizeDraftModel: use case %d name %q yields an empty identity slug", i+1, uc.Name)
		}
		uc.ID = id
		// variationOf: authored as the CORE use case's NAME on a non-core use case,
		// and meaningless on a core one. A pointer to "" is a third state that says
		// nothing — normalize it to absent where absence is the correct reading (a
		// CORE use case is a variation of nothing), and LEAVE it empty on a non-core
		// use case, where it is a missing back-reference that ValidateModelIdentities
		// must reject by name rather than have silently nil-ed away.
		if uc.VariationOf != nil {
			if Slug(*uc.VariationOf) == "" {
				if uc.Classification == ClassCore {
					uc.VariationOf = nil
				}
			} else {
				v := Slug(*uc.VariationOf)
				uc.VariationOf = &v
			}
		}
		// roleSlug→actor-id map for re-anchoring the node references below.
		actorIDByRoleSlug := make(map[string]string, len(uc.Actors))
		for j := range uc.Actors {
			a := &uc.Actors[j]
			aid := Slug(a.Role)
			if aid == "" {
				return fmt.Errorf("projectstate.FinalizeDraftModel: use case %q actor %d role %q yields an empty identity slug", uc.Name, j+1, a.Role)
			}
			a.ID = aid
			actorIDByRoleSlug[aid] = aid
		}
		if uc.Activity == nil {
			continue
		}
		for k := range uc.Activity.Nodes {
			n := &uc.Activity.Nodes[k]
			if n.LinkedActorID != nil {
				if aid, ok := actorIDByRoleSlug[Slug(*n.LinkedActorID)]; ok {
					n.LinkedActorID = &aid
				}
			}
			// DecidedBy may legally name a Component instead of an actor; only
			// re-anchor values that resolve to one of this use case's actors.
			if n.DecidedBy != nil {
				if aid, ok := actorIDByRoleSlug[Slug(*n.DecidedBy)]; ok {
					n.DecidedBy = &aid
				}
			}
		}
	}
	return nil
}

// ValidateModelIdentities is the identity-integrity gate: every identity a model
// carries, and every reference to one, must be non-EMPTY — not merely present.
//
// WHY THIS IS GO AND NOT SCHEMA (founder ruling 2026-08-13): JSON Schema
// `required` is a presence check. `""` satisfies it. The contract corpus
// deliberately carries no minLength/pattern — the schema states the SHAPE, the
// code states what the values must MEAN. That division is what this function
// implements, and its absence is what let a CoreUseCases commit with thirteen
// id-less actors (Actor.required was already ["id","role"]) and dead-end the
// architecture step two artifacts downstream, where the failure was expensive to
// diagnose and impossible to repair in place (todomvc bench
// run-20260812T012915Z).
//
// It reports EVERY violation at once, named by the entity's human-readable name,
// so a drafting agent can correct the whole document in one pass rather than
// discovering the faults one gate-rejection at a time.
//
// Scope: the two models that carry an identity GRAPH (CoreUseCases, System), and the
// mission's objectives, whose statement is the identity every later artifact traces to.
// Models whose identities are their own content (a glossary term, a volatility
// id) are guarded by methodcheck's per-artifact rules. Semantic RESOLUTION —
// does this reference name an entity that exists — stays with methodcheck
// (CUC-ACTOR-ID, CC-*); this gate owns emptiness only, and runs first because an
// empty reference cannot resolve by definition.
func ValidateModelIdentities(model ArtifactModel) error {
	var problems []string
	switch m := model.(type) {
	case *CoreUseCases:
		problems = coreUseCaseIdentityProblems(m)
	case *System:
		problems = systemIdentityProblems(m)
	case *MissionStatement:
		problems = missionProblems(m)
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%d identity problem(s) — an id must be non-EMPTY (\"\" satisfies the schema and then breaks every consumer that resolves it), and a component id must be its own kebab slug (its contract key is derived from it):\n  - %s",
		len(problems), strings.Join(problems, "\n  - "))
}

// missionProblems collects what is wrong with a mission's identities and its delivery surfaces.
// An objective IS its statement — every later artifact traces back to it — so a blank one is an
// empty identity: RUN-011 committed seven of them after a lenient decode dropped the agent's "text"
// field. The delivery surfaces (FPC W6) are the channels the brief commits the system to, and
// non-emptiness lives here in Go, not in the schema (presence-only `required`): at least one entry,
// each with a non-blank source (the brief's words), an objective naming exactly one of the
// mission's objective numbers, a kind listed once, and an audience that agrees with the kind.
func missionProblems(m *MissionStatement) []string {
	var problems []string
	for i, o := range m.Objectives {
		problems = nonEmptyID(problems, o.Statement, fmt.Sprintf("objective %d: statement", i+1))
	}
	return append(problems, deliverySurfaceProblems(m)...)
}

func deliverySurfaceProblems(m *MissionStatement) []string {
	if len(m.DeliverySurfaces) == 0 {
		return []string{"deliverySurfaces is empty: list one entry per channel the brief commits the system to (web, rest, mcpTools, mcpApp)"}
	}
	held := map[int]int{}
	for _, o := range m.Objectives {
		held[o.Number]++
	}
	var problems []string
	seen := map[Surface]bool{}
	for i, d := range m.DeliverySurfaces {
		label := fmt.Sprintf("deliverySurfaces[%d] (%s)", i, d.Kind)
		kind, err := projectmodel.ParseSurface(string(d.Kind))
		switch {
		case err != nil:
			problems = append(problems, label+": "+err.Error())
		case seen[d.Kind]:
			problems = append(problems, label+": the kind is listed twice")
		default:
			if want := audienceOf(kind); d.Audience != want {
				problems = append(problems, fmt.Sprintf("%s: audience is %q, but %s serves a %s audience", label, d.Audience, d.Kind, want))
			}
		}
		seen[d.Kind] = true
		problems = nonEmptyID(problems, d.Source, label+": source")
		switch held[d.Objective] {
		case 1:
		case 0:
			problems = append(problems, fmt.Sprintf("%s: objective %d is not one of the mission's objective numbers", label, d.Objective))
		default:
			problems = append(problems, fmt.Sprintf("%s: objective %d is held by %d objectives, so it names none of them", label, d.Objective, held[d.Objective]))
		}
	}
	return problems
}

// audienceOf is who a surface serves: web and mcpApp serve people, rest and mcpTools machines.
func audienceOf(k projectmodel.SurfaceKind) Audience {
	switch k.(type) {
	case projectmodel.WebSurface, projectmodel.MCPAppSurface:
		return AudienceHuman
	case projectmodel.RESTSurface, projectmodel.MCPToolsSurface:
		return AudienceMachine
	}
	return AudienceMachine
}

// nonEmptyID appends a problem when an identity is blank. label already names
// the owning entity, so the message reads as one sentence.
func nonEmptyID(problems []string, value, label string) []string {
	if strings.TrimSpace(value) == "" {
		return append(problems, label+" is empty")
	}
	return problems
}

// coreUseCaseIdentityProblems collects the empty identities in a CoreUseCases:
// use-case and actor ids, the variation-of back-reference, and the activity
// diagram's node ids / edge endpoints / actor links.
func coreUseCaseIdentityProblems(c *CoreUseCases) []string {
	var problems []string
	for i, d := range c.Decisions {
		uc := d.UseCase
		name := uc.Name
		if name == "" {
			name = fmt.Sprintf("(unnamed use case %d)", i+1)
		}
		problems = nonEmptyID(problems, uc.ID, fmt.Sprintf("use case %q: id", name))
		if uc.VariationOf != nil {
			problems = nonEmptyID(problems, *uc.VariationOf, fmt.Sprintf("use case %q: variationOf", name))
		}
		for j, a := range uc.Actors {
			problems = nonEmptyID(problems, a.ID, fmt.Sprintf("use case %q actor %d (role %q): id", name, j+1, a.Role))
		}
		if uc.Activity == nil {
			continue
		}
		problems = append(problems, activityDiagramIdentityProblems(uc.Activity, name)...)
	}
	return problems
}

// activityDiagramIdentityProblems collects the empty identities inside one
// use case's activity diagram.
func activityDiagramIdentityProblems(a *ActivityDiagram, ucName string) []string {
	var problems []string
	for k, n := range a.Nodes {
		problems = nonEmptyID(problems, n.ID, fmt.Sprintf("use case %q node %d (label %q): id", ucName, k+1, n.Label))
		if n.LinkedActorID != nil {
			problems = nonEmptyID(problems, *n.LinkedActorID, fmt.Sprintf("use case %q node %q: linkedActorId", ucName, n.ID))
		}
		if n.DecidedBy != nil {
			problems = nonEmptyID(problems, *n.DecidedBy, fmt.Sprintf("use case %q node %q: decidedBy", ucName, n.ID))
		}
	}
	for k, e := range a.Edges {
		problems = nonEmptyID(problems, e.From, fmt.Sprintf("use case %q edge %d: from", ucName, k+1))
		problems = nonEmptyID(problems, e.To, fmt.Sprintf("use case %q edge %d: to", ucName, k+1))
	}
	return problems
}

// systemIdentityProblems collects the empty identities in a System: component
// ids, relationship endpoints, and every dynamic view's use-case id, step node
// id, and call endpoints.
func systemIdentityProblems(s *System) []string {
	var problems []string
	for i, c := range s.Components {
		name := c.Name
		if name == "" {
			name = fmt.Sprintf("(unnamed component %d)", i+1)
		}
		problems = nonEmptyID(problems, c.ID, fmt.Sprintf("component %q: id", name))
		if c.ID != "" && Slug(c.ID) != c.ID {
			problems = append(problems, fmt.Sprintf("component %q: id %q is not a kebab slug (lowercase letters and digits joined by single hyphens) — use %q", name, c.ID, Slug(c.ID)))
		}
	}
	for i, r := range s.Relationships {
		problems = nonEmptyID(problems, r.From, fmt.Sprintf("relationship %d (label %q): from", i+1, r.Label))
		problems = nonEmptyID(problems, r.To, fmt.Sprintf("relationship %d (label %q): to", i+1, r.Label))
	}
	for i, v := range s.DynamicViews {
		title := v.Title
		if title == "" {
			title = fmt.Sprintf("(untitled view %d)", i+1)
		}
		problems = nonEmptyID(problems, v.UseCaseID, fmt.Sprintf("dynamic view %q: useCaseId", title))
		problems = nonEmptyID(problems, v.Key, fmt.Sprintf("dynamic view %q: key", title))
		for j, st := range v.Steps {
			problems = nonEmptyID(problems, st.ActivityNodeID, fmt.Sprintf("dynamic view %q step %d: activityNodeId", title, j+1))
			for k, call := range st.Calls {
				problems = nonEmptyID(problems, call.From, fmt.Sprintf("dynamic view %q step %d call %d: from", title, j+1, k+1))
				problems = nonEmptyID(problems, call.To, fmt.Sprintf("dynamic view %q step %d call %d: to", title, j+1, k+1))
			}
		}
	}
	return problems
}

// servicecontract.go holds the typed service-contract corpus model for the
// construction head-state. project.json (.serviceContracts) is the OWNER of each
// built component's service contract; the value is a contract DOCUMENT — the same
// shape the per-component `contract.schema.json` carries (a `title`, a `$defs` map
// of JSON Schemas, and an `interface` describing the RPC surface), plus the
// self-describing metadata (component key, Method layer, target Go package) that
// makes the document buildable by modelgen straight from project.json.
//
// DESIGN: data shapes round-trip as raw JSON (json.RawMessage) so the stored
// document is byte-identical across an EncodeProjectJSON → DecodeProjectJSON cycle;
// the Go encoder's MarshalIndent pass re-indents every raw node uniformly, so the
// committed project.json is canonical. The Interface mirrors codegen.Interface but
// keeps each schema node as raw JSON for the same byte-fidelity reason.

// ServiceContract is one component's service contract, stored as a contract
// document in Project.ServiceContracts (keyed by component name). It is the OWNER
// of the contract for the built components — the per-component contract.schema.json
// is a render-on-read of this entry (and is removed in a later stage). Additive,
// nil until seeded.
type ServiceContract struct {
	// Component is the contract key/name (e.g. "artifactAccess").
	Component string `json:"component"`
	// Layer is the Method layer (Client | Manager | Engine | ResourceAccess | Utility).
	Layer string `json:"layer"`
	// GoPackage is the target Go package for codegen (e.g.
	// "internal/resourceaccess/artifact"). Empty for un-migrated stub entries.
	GoPackage string `json:"goPackage,omitempty"`
	// OwnedPaths are the module-relative Go package directories, besides GoPackage,
	// whose hand-written code this component owns (e.g. "cmd/aiarch-state-mcp", the
	// binary fronting projectStateAccess). A service task's edit scope is its
	// contracts' GoPackage plus these. Each entry is a clean directory (no leading or
	// trailing slash, no "..", no wildcard), is not equal to, inside or containing any
	// contract's GoPackage, and is owned by one contract only; decode refuses a
	// document that breaks this. Omitted when empty, so existing documents round-trip
	// unchanged.
	OwnedPaths []string `json:"ownedPaths,omitempty"`
	// Infra is the approved framework-* infrastructure each ResourceAccess binds to
	// (e.g. ["Git"], ["Postgres"], or both for projectstate). modelgen emits one
	// New<Infra><Component> impl struct + DI constructor per infra. Empty for
	// engines/managers/stubs. Carried on the struct so the codec preserves it across
	// the EncodeProjectJSON → DecodeProjectJSON round-trip.
	Infra []string `json:"infra,omitempty"`
	// Deps is a MANAGER contract's ordered constructor dependency list. Each entry is
	// either a COMPONENT dep ({name, component} — `component` is the dependency's
	// contract key, resolved by modelgen to its published interface type) or a PLAIN
	// dep ({name, goType[, goImport]} — a non-component constructor param such as a
	// Temporal client, a config scalar, or a resolver func the generator cannot derive
	// from a component). modelgen turns this list into the generated
	// New<Iface>(deps…) <Iface> DI constructor. Empty for engines/RAs/stubs and for
	// un-migrated managers. Carried on the struct so the codec preserves it across the
	// EncodeProjectJSON → DecodeProjectJSON round-trip.
	Deps []ContractDep `json:"deps,omitempty"`
	// Stub marks an unbuilt component whose contract is authored (goPackage + $defs +
	// interface) but whose implementation does not yet exist. modelgen emits a fully
	// generated not-implemented impl (an unexported impl struct + no-arg public
	// constructor whose every method returns the layer's not-implemented error) so the
	// component compiles before it is built; as it is constructed later the generated
	// bodies are replaced and this flag is cleared. Built entries omit it.
	Stub bool `json:"stub,omitempty"`
	// RailAuthority marks a ResourceAccess as the merge-authority for its writes: its
	// non-read-only ops stay AgentHidden in the internal MCP tool surface (internaltoolsgen),
	// replaced for agents by composed Manager verbs.
	RailAuthority bool `json:"railAuthority,omitempty"`
	// Title is the contract document title (e.g. "artifact contract").
	Title string `json:"title"`
	// Defs is the document's `$defs` — each value is a JSON Schema, stored raw so
	// it round-trips exactly. Omitted when empty (un-migrated stubs).
	Defs map[string]json.RawMessage `json:"$defs,omitempty"`
	// Interface is the component's interface (the RPC surface): name, layer, ops.
	Interface ContractInterface `json:"interface"`
	// ErrorModel points at the contract's error model: the $def, and its discriminator property,
	// whose string enum is the codes the contract fails with (projectmodel.ErrorModel; the plan
	// gate holds a Fails or a failNext code to it). Nil when the contract declares none; omitted
	// then, so a document without one round-trips unchanged.
	ErrorModel *projectmodel.ErrorModel `json:"errorModel,omitempty"`
	// ErrorKinds maps each code of the error model that is not a platform error kind to the kind it
	// reaches a caller as (CONTRACT-ERROR-KIND; projectmodel.Contract.ErrorKinds).
	ErrorKinds map[string]string `json:"errorKinds,omitempty"`
	// Notes is freeform human-authored commentary attached to the contract entry
	// (e.g. drift/annotation notes from a review pass). It is NEVER produced by
	// schemagen and is not part of the contract document proper (title/$defs/
	// interface) — contractfold preserves it byte-for-byte across a fold rather
	// than replacing it. Empty/absent for entries with no notes.
	Notes string `json:"notes,omitempty"`
}

// ContractDep is one manager constructor dependency stored in a MANAGER
// ServiceContract's Deps. A COMPONENT dep names a dependency contract by its key in
// Component (resolved by modelgen to that component's published interface type); a
// PLAIN dep instead carries an explicit GoType (+ optional GoImport) for a
// constructor param that is not itself a component (a Temporal client, a config
// scalar, a resolver func). Exactly one of Component / GoType is set.
type ContractDep struct {
	// Name is the constructor parameter name (and the builder argument name).
	Name string `json:"name"`
	// Component is the dependency's contract key (COMPONENT dep). Empty for a PLAIN dep.
	Component string `json:"component,omitempty"`
	// GoType is the verbatim Go type of a PLAIN dep. Empty for a COMPONENT dep.
	GoType string `json:"goType,omitempty"`
	// GoImport is the single import path a PLAIN dep's GoType needs (optional).
	GoImport string `json:"goImport,omitempty"`
	// Setting names the deployment setting that supplies a PLAIN dep's value (cfg.<Field> in
	// the production composition, the setting's default in a generated scenario subject), so
	// no composition-root hook has to. Optional; its type must suit GoType.
	Setting string `json:"setting,omitempty"`
}

// ContractInterface mirrors codegen.Interface: the generated Go interface's name,
// its Method layer, and its operations.

// ContractOperation is one method on the interface: its name, ordered parameters,
// an optional result schema, and whether it returns an error.
type ContractOperation struct {
	Name string `json:"name"`
	// Params is the ordered parameter list. A nil slice encodes as `null` (no
	// omitempty) to match the contract-document shape codegen writes.
	Params []ContractParam `json:"params"`
	// Result is the result type's JSON Schema node (raw); omitted when the op has
	// no result.
	Result json.RawMessage `json:"result,omitempty"`
	Error  bool            `json:"error"`
	// ReadOnly marks an operation that only observes (the platform's projectmodel field of the
	// same name): methodcheck holds a test probe to one. Nobody authors it. An Engine, ResourceAccess
	// or Utility operation's comes from its name (OperationReadOnly); a Manager's from its designed
	// call chain (ManagerOpsReadOnly); a machine client's copies its Manager's and a browser
	// surface's comes from the Manager operations it fans into. Omitted when false, so every
	// operation that does not set it keeps its committed bytes.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Blocking marks a read-only operation that waits for something to happen (a long poll): the
	// platform's methodcheck.ContractOperation.Blocking. Unlike ReadOnly it is the author's word and
	// nothing derives it: an operation is blocking only when its contract says so (SPEC §5.2), never
	// by its name. A blocking read observes nothing a test can state, so the design gate OBS-E
	// requires a non-blocking read beside it. Nil when the contract does not say: a read-only
	// operation named for a long poll must say either way (methodcheck CONTRACT-BLOCKING-DECLARED), so
	// the state keeps whether it was said (final-review A5) and never writes a blocking the author
	// did not. Read it with IsBlocking.
	Blocking *bool `json:"blocking,omitempty"`
	// UI optionally marks this operation as rendering an MCP App view.
	// Ops without it stay plain tools. See docs/superpowers/specs/2026-07-13-mcp-apps-design.md §3.5.
	UI *OpUI `json:"ui,omitempty"`
}

// IsBlocking reports whether the operation is declared blocking; an operation that says nothing is not.
func (o ContractOperation) IsBlocking() bool { return o.Blocking != nil && *o.Blocking }

// OpUI is the MCP-Apps view annotation on a service-contract operation.
type OpUI struct {
	// View is the webApp view-registry id rendered when this op's tool fires.
	View string `json:"view"`
}

// ContractParam is one operation parameter. Schema is a JSON Schema node (raw) —
// either a `$ref` into the contract's `$defs` or an inline schema. Pointer marks a
// nullable pointer parameter.
type ContractParam struct {
	Name    string          `json:"name"`
	Pointer bool            `json:"pointer,omitempty"`
	Schema  json.RawMessage `json:"schema"`
}

// phasearchitects.go holds the typed named artifact and testing-state records
// owned by the projectstate RA (feedback_method_models_owned_by_ra). All records
// are plain Go structs with json tags; they live in project.json under
// .phaseArtifacts and .testingState respectively.

// --- Phase artifact records ---

// SRSRecord is the Requirements phase artifact for a service or deployment activity.

// TestPlanRecord is the TestPlan phase artifact (per-service/frontend slice): the test
// engineer's fill of the contract's generated plan form (test-plan redesign SPEC §5.9).
// There is no system-level test plan any more (spec §7).

// IntegrationNoteRecord is the Integration phase artifact produced when the
// senior-developer integrates the component and merges the integration PR.

// UXRequirementsRecord is the Requirements phase artifact for frontend activities.

// UIDesignRecord is the DetailedDesign phase artifact for frontend activities
// (UI designs, wireframes, component specs). Review: founder + ux-reviewer + PM + architect.

// ProvisioningSpecRecord is the Requirements phase artifact for deployment activities.

// DeployNoteRecord is the Integration phase artifact for deployment activities
// (convergence verification output).

// DocOutlineRecord is the Requirements phase artifact for documentation activities.

// DocNoteRecord is the Integration phase artifact for documentation activities
// (review completion note).

// PhaseArtifacts holds all phase-scoped artifacts produced during Phase-3 construction.
// Keyed by component/surface/resource/doc name (the same key used in ServiceContracts).
// Additive: nil until the first RecordPhaseArtifactProduced call.

// --- Testing state records (§1c / design §2.3) ---

// QualityGate is one human-escalation gate defined by the N-QA activity (§4).
// When the construction Manager encounters a gate matching the current activity+phase,
// it consults interventionEngine: Before mode pauses before dispatch; After mode
// pauses after merge; OnReviewFail forces escalate on any review failure.

// e.g. "C-PE" or ActivityType.String()
// ActivityMethodPhase.String()
// "before" | "after" | "onReviewFail"
// "escalate" | "takeover"

// DefectRecord is one defect recorded in TestingState (§1c).
type DefectRecord struct {
	ID         string     `json:"id"`
	Title      string     `json:"title"`
	Severity   string     `json:"severity"` // "critical" | "high" | "medium" | "low"
	FiledAt    *time.Time `json:"filedAt,omitempty"`
	ResolvedAt *time.Time `json:"resolvedAt,omitempty"`
	Note       string     `json:"note,omitempty"`
}

// CheckRun, CheckResult, TestPlanRecord and the Fill sum are GENERATED from $defs
// (contract.gen.go): a CheckRun is one venue run of a task's computed checks (agent task
// spec; it replaces the deterministic component testing wave's TestRun), recorded by the
// venue; a TestPlanRecord is the fill of a contract's plan form, one answer per hole (its
// codec is the test plan record section below). The former hand-written
// TestStep/TestCase/TestScenario/SystemTestPlan (the N-STP system test plan) are retired
// with the activity that authored them (spec §7).

// HarnessModule is the output of the N-STH activity (§1c TestVariantHarness).
type HarnessModule struct {
	RepoRef    string     `json:"repoRef,omitempty"` // corpus path / PR ref
	Status     string     `json:"status,omitempty"`  // "" | "approved"
	ApprovedAt *time.Time `json:"approvedAt,omitempty"`
}

// PerfHarness is the output of the N-PERF activity (§1c TestVariantPerf).
type PerfHarness struct {
	RepoRef    string     `json:"repoRef,omitempty"`
	Status     string     `json:"status,omitempty"`
	ApprovedAt *time.Time `json:"approvedAt,omitempty"`
}

// TestingState holds the project-level testing artifacts produced by N-* activities
// and, since the deterministic component testing wave, the per-component test runs
// the venue records on a task (CheckRuns). Additive: nil until the
// first testing activity produces output.
type TestingState struct {
	HarnessModule      *HarnessModule `json:"harnessModule,omitempty"`
	PerfHarness        *PerfHarness   `json:"perfHarness,omitempty"`
	QualityGates       []QualityGate  `json:"qualityGates,omitempty"`
	QualityAuditReport string         `json:"qualityAuditReport,omitempty"`
	CheckRuns          []CheckRun     `json:"checkRuns,omitempty"`
	Defects            []DefectRecord `json:"defects,omitempty"`
	// PlanDefects are integration's allegations that a scenario's binding is wrong. Each
	// carries an id, so sibling activities' records merge as a set.
	PlanDefects []PlanDefectReport `json:"planDefects,omitempty"`
	// PlanBlockers are test-plan tasks' admitted reports that a plan is blocked only by design
	// findings the plan cannot clear (reportPlanBlocker, SPEC §9). Keyed by id like PlanDefects.
	PlanBlockers []PlanBlockerReport `json:"planBlockers,omitempty"`
}

// PlanDefectReport is one integration attempt's allegation against one contract's test plan.
// An allegation and nothing more: the test-engineer re-derives the named bindings and the
// review rules on fault. The agent names Contract, Scenarios and Reason. The rest is the
// verb's: Revision ties the report to the attempt it was made under, and Baseline is what lets
// the review see a re-plan that changed more than it was asked to, and a later attempt see a
// binding already upheld. Both outlive a continue-as-new and a fresh run, being on the branch.
type PlanDefectReport struct {
	// ID is "<revision>:<contract>", so a repeat under one attempt replaces.
	ID       string `json:"id"`
	Activity string `json:"activity"`
	Task     string `json:"task"`
	Revision string `json:"revision"`
	Contract string `json:"contract"`
	// Holes are the HoleIDs of the committed fill the report alleges are answered wrongly.
	Holes []string `json:"holes"`
	// Scenarios are the scenarios those holes belong to (PlanDefectScenarios), stamped by the verb:
	// the scenarios the attempt's run must have failed for the report to be admitted.
	Scenarios []string `json:"scenarios"`
	Reason    string   `json:"reason"`
	// Baseline digests every answer of every plan of the component when the report was made, keyed
	// "<contract>:<hole>" (PlanHoleDigests).
	Baseline map[string]string `json:"baseline"`
}

// PlanDefectScenarios is the scenarios the named holes belong to, sorted and once each: a hole of a
// scenario is "<scenario>/...", and a plan-wide hole (principal/<actor>, subjects) belongs to none.
func PlanDefectScenarios(holes []string) []string {
	seen := map[string]bool{}
	for _, h := range holes {
		if strings.HasPrefix(h, "principal/") || h == string(testplan.SubjectsHole) {
			continue
		}
		if scn, _, ok := strings.Cut(h, "/"); ok && scn != "" {
			seen[scn] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// ---------------------------------------------------------------------------------
// THE PLAN BLOCKER AND ITS ROUTE BY OWNER (SPEC §9). A test-plan task whose plan is blocked only
// by design findings files a PlanBlockerReport (the generated $defs type); the verb admits it and
// stamps each finding's OwnerRoute, and the delivery Manager routes by it. RouteByOwner replaces
// only the routing guess on this path: AttributeRule's slot attribution is unchanged.
// ---------------------------------------------------------------------------------

// planBlockerFindingFields is PlanBlockerFinding without its sum-typed member's codec.
type planBlockerFindingFields PlanBlockerFinding

// planBlockerFindingWire is PlanBlockerFinding's wire form: the route is the sum's envelope.
type planBlockerFindingWire struct {
	planBlockerFindingFields
	Route json.RawMessage `json:"route"`
}

// MarshalJSON writes the finding with its route as the sum's {"kind","model"} envelope.
func (f PlanBlockerFinding) MarshalJSON() ([]byte, error) {
	if f.Route == nil {
		return nil, fmt.Errorf("plan blocker finding %s: no route", f.Ref)
	}
	raw, err := MarshalOwnerRoute(f.Route)
	if err != nil {
		return nil, err
	}
	w := planBlockerFindingWire{planBlockerFindingFields: planBlockerFindingFields(f), Route: raw}
	w.planBlockerFindingFields.Route = nil
	return json.Marshal(w)
}

// UnmarshalJSON strictly decodes a finding: its route must be one of the sum's kinds.
func (f *PlanBlockerFinding) UnmarshalJSON(raw []byte) error {
	var w planBlockerFindingWire
	if err := decodeStrictJSON(raw, &w); err != nil {
		return err
	}
	route, err := decodeSum(w.Route, "plan blocker route", newOwnerRouteForKind)
	if err != nil {
		return err
	}
	*f = PlanBlockerFinding(w.planBlockerFindingFields)
	f.Route = route
	return nil
}

// PlanBlockerID is the id a report made under revision against contract's plan is filed under.
func PlanBlockerID(revision, contract string) string { return revision + ":" + contract }

// UpsertPlanBlocker files r under its id in the testing state: a repeat under one attempt replaces.
func UpsertPlanBlocker(p *Project, r PlanBlockerReport) {
	if p.TestingState == nil {
		p.TestingState = &TestingState{}
	}
	ts := p.TestingState
	// Only the current report of an activity's contract keeps the plan it offered: an earlier attempt's
	// plan is spent, and a fill runs to hundreds of KB.
	ClearOfferedPlans(p, r.Activity, r.Contract)
	if i := slices.IndexFunc(ts.PlanBlockers, func(o PlanBlockerReport) bool { return o.ID == r.ID }); i >= 0 {
		ts.PlanBlockers[i] = r
		return
	}
	ts.PlanBlockers = append(ts.PlanBlockers, r)
}

// ClearOfferedPlans drops the offered plan (PlanBlockerReport.Plan) of every report activity filed for
// contract: a later report replaces it (UpsertPlanBlocker), and a recorded plan spends it (the plan is
// no longer blocked). So the document holds at most one offered plan per blocked plan.
func ClearOfferedPlans(p *Project, activity, contract string) {
	if p.TestingState == nil {
		return
	}
	for i := range p.TestingState.PlanBlockers {
		if r := &p.TestingState.PlanBlockers[i]; r.Activity == activity && r.Contract == contract {
			r.Plan = nil
		}
	}
}

// lifecycle artifact kinds the owner routes judge (method-assets lifecycles.json).
const (
	lifecycleArtifactDetailedDesign = "DetailedDesign"
	lifecycleArtifactSystem         = "System"
	lifecycleArtifactCoreUseCases   = "CoreUseCases"
	lifecycleArtifactSTP            = "STP"
)

// FindingOwnerText names who must act on a typed finding.
func FindingOwnerText(o testplan.Owner) string {
	switch v := o.(type) {
	case testplan.ThisPlan:
		return "this test plan"
	case testplan.DetailedDesign:
		return "the detailed design of " + v.Component
	case testplan.Architecture:
		return "the architecture (the System's dynamic views)"
	case testplan.UseCases:
		return "the core use cases"
	case testplan.Platform:
		return "the platform (it lacks " + v.Capability + ")"
	}
	return fmt.Sprintf("%T", o) // unreachable: the switch is exhaustive over the sealed sum
}

// RemedyText names one typed remedy, the change by its type name (AddReadOp, DrawRead, ...).
func RemedyText(r testplan.Remedy) string {
	switch v := r.(type) {
	case testplan.FillHole:
		return fmt.Sprintf("fill hole %s (%s)", v.Hole, v.Constraint)
	case testplan.PickOption:
		return fmt.Sprintf("pick one of %v for hole %s", v.Options, v.Hole)
	case testplan.AmendContract:
		return fmt.Sprintf("amend contract %s op %s: %s", v.Contract, v.Op, changeText(v.Change))
	case testplan.AmendView:
		return fmt.Sprintf("amend view %s node %s: %s", v.UseCase, v.Node, changeText(v.Change))
	case testplan.AmendUseCase:
		return fmt.Sprintf("amend use case %s node %s: %s", v.UseCase, v.Node, changeText(v.Change))
	case testplan.PlatformGap:
		return "platform gap: " + v.Capability
	}
	return fmt.Sprintf("%T", r) // unreachable: the switch is exhaustive over the sealed sum
}

// changeText is a typed change as its type name and fields: AddReadOp{Over:message-bus}.
func changeText(c any) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", c), "testplan.") + fmt.Sprintf("%+v", c)
}

// TypedFindingText is a typed finding's owner and remedies, as a refusal states them.
func TypedFindingText(t testplan.Finding) string {
	rs := t.Remedies()
	names := make([]string, 0, len(rs))
	for _, r := range rs {
		names = append(names, RemedyText(r))
	}
	return "owner: " + FindingOwnerText(t.Owner()) + "; remedies: " + strings.Join(names, " | ")
}

// BlockerCandidate is one typed finding of a run as a plan blocker's admission reads it.
type BlockerCandidate struct {
	// Ref is "<code>@<location section>", what a report names the finding by (preflight F-14).
	Ref   string
	Owner testplan.Owner
	// IsError is whether the finding fails the gate (every testplan finding but the STALE/extra and
	// OBS/no-host Warnings).
	IsError bool
	// InScope is whether the finding sits where the reported plan reads: on one of the reporting
	// component's contracts or a contract it calls, or in a use case its component takes part in, or
	// in the plan itself. One stp cannot reopen a design its plan never touches.
	InScope bool
	// Text is the finding's message with its owner and typed remedies: the change request.
	Text string
}

// blockerScope is where a component's plan reads: its own contracts and those of the components it
// calls (System relationships), and the use cases whose dynamic views draw a call from or to it.
type blockerScope struct {
	contracts map[string]bool
	useCases  map[string]bool
}

// scopeOf is componentID's blockerScope over p.
func scopeOf(p *Project, componentID string, own []string) blockerScope {
	s := blockerScope{contracts: map[string]bool{}, useCases: map[string]bool{}}
	for _, c := range own {
		s.contracts[c] = true
	}
	sys, ok := scenarioCommittedModel[*System](p, KindSystem)
	if !ok {
		return s
	}
	for _, r := range sys.Relationships {
		if r.From != componentID {
			continue
		}
		for _, c := range ComponentContracts(p, r.To) {
			s.contracts[c] = true
		}
	}
	for _, v := range sys.DynamicViews {
		for _, st := range v.Steps {
			if slices.ContainsFunc(st.Calls, func(c TraceCall) bool { return c.From == componentID || c.To == componentID }) {
				s.useCases[v.UseCaseID] = true
			}
		}
	}
	return s
}

// holds reports whether the locus sits in the scope.
func (s blockerScope) holds(at testplan.Locus) bool {
	switch v := at.(type) {
	case testplan.HoleLocus:
		return true
	case testplan.ContractLocus:
		return s.contracts[v.Contract]
	case testplan.ViewLocus:
		return s.useCases[v.UseCase]
	case testplan.UseCaseLocus:
		return s.useCases[v.UseCase]
	}
	return false // unreachable: the switch is exhaustive over the sealed sum
}

// ComponentContracts is the contract keys componentID files its contracts under: its own key and
// every facet filed as its. None for a component the committed System gives no key.
func ComponentContracts(p *Project, componentID string) []string {
	key, ok := ContractKeyOf(p, componentID)
	if !ok {
		return nil
	}
	out := []string{key}
	for k, sc := range p.ServiceContracts {
		if k != key && (sc.Component == key || sc.Component == componentID) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// BlockerCandidates is every typed finding of a run as the admission of componentID's plan blocker
// reads it, owned as MirrorBlockerOwners says.
func BlockerCandidates(p *Project, componentID string, fs []testplan.Finding) []BlockerCandidate {
	scope := scopeOf(p, componentID, ComponentContracts(p, componentID))
	out := make([]BlockerCandidate, 0, len(fs))
	for _, f := range fs {
		m := f.ToMethodcheck()
		section := ""
		if m.Location != nil {
			section = m.Location.Section
		}
		// Trimmed as AdmitBlockerRefs trims a named ref: a contract-wide locus renders "... op " with
		// nothing after it, which a trimmed ref would otherwise never match.
		out = append(out, BlockerCandidate{
			Ref: strings.TrimSpace(f.Code + "@" + section), Owner: f.Owner(), IsError: m.Severity == methodcheck.SeverityError,
			InScope: scope.holds(f.At()),
			Text:    f.Code + " at " + section + ": " + f.Message() + " (" + TypedFindingText(f) + ")",
		})
	}
	return MirrorBlockerOwners(p, out)
}

// MirrorBlockerOwners is run with each candidate owned as MirroredOwner says: a machine client's design
// finding is its Manager's, so a client stp's blocker re-opens the Manager's design review (a derived
// contract has no review of its own), and the two halves of a finding the platform split between the
// client and its Manager (one code@locus, two owners) are one owner's, so their reference names one
// design to re-open. run is not modified.
func MirrorBlockerOwners(p *Project, run []BlockerCandidate) []BlockerCandidate {
	mirrors := MachineClientMirrors(p)
	out := slices.Clone(run)
	for i := range out {
		out[i].Owner = MirroredOwner(mirrors, out[i].Owner)
	}
	return out
}

// maxBlockerRefsListed caps the run's finding references a refusal lists.
const maxBlockerRefsListed = 20

// AdmitBlockerRefs admits a plan blocker over a run's candidates, and routes each named finding by its
// owner (RouteByOwner): it refuses while any Error candidate is the plan's own; a reference no
// candidate holds; a reference that names findings of different owners (no first match decides); a
// warning; and a finding outside the reported plan's scope. own is the reporting component's
// contracts and contract the reported one. The named findings come back once each, in the order named.
func AdmitBlockerRefs(run []BlockerCandidate, refs, own []string, contract string) ([]PlanBlockerFinding, error) {
	named, err := admitBlockerRefs(run, refs, own, contract, nil)
	if err != nil {
		return nil, err
	}
	if len(named) == 0 {
		return nil, fmt.Errorf("the report names no finding; name each blocking finding as <code>@<locus>")
	}
	return named, nil
}

// admitBlockerRefs is AdmitBlockerRefs with the plan's own findings under the references of claimed
// (the claims the platform admitted, judgeClaims) not refusing the report, and no finding named
// allowed.
func admitBlockerRefs(run []BlockerCandidate, refs, own []string, contract string, claimed map[string]PlanBlockerFinding) ([]PlanBlockerFinding, error) {
	var planOwned []string
	byRef := map[string][]BlockerCandidate{}
	for _, f := range run {
		if _, admitted := claimed[f.Ref]; admitted {
			continue
		}
		if _, mine := f.Owner.(testplan.ThisPlan); mine && f.IsError {
			planOwned = append(planOwned, f.Ref)
		}
		byRef[f.Ref] = append(byRef[f.Ref], f)
	}
	if len(planOwned) > 0 {
		return nil, fmt.Errorf("the plan owns %d finding(s), which only the plan can clear, so it is not blocked: %s",
			len(planOwned), strings.Join(planOwned, "; "))
	}
	var named []PlanBlockerFinding
	seen := map[string]bool{}
	for _, raw := range refs {
		ref := strings.TrimSpace(raw)
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		f, err := oneCandidate(byRef[ref], ref, run)
		if err != nil {
			return nil, err
		}
		named = append(named, PlanBlockerFinding{Ref: ref, Message: f.Text, Route: RouteByOwner(routeSelf(f.Owner, own, contract), f.Owner)})
	}
	return named, nil
}

// oneCandidate is the one admissible candidate a reference names, or why there is none.
func oneCandidate(matches []BlockerCandidate, ref string, run []BlockerCandidate) (BlockerCandidate, error) {
	if len(matches) == 0 {
		return BlockerCandidate{}, fmt.Errorf("no finding of the current run is %q; the run's findings are: %s", ref, blockerRefList(run))
	}
	f := matches[0]
	for _, o := range matches[1:] {
		if FindingOwnerText(o.Owner) != FindingOwnerText(f.Owner) {
			return BlockerCandidate{}, fmt.Errorf("%q names findings of different owners (%s; %s), so it cannot say whose design to re-open",
				ref, FindingOwnerText(f.Owner), FindingOwnerText(o.Owner))
		}
		f.IsError, f.InScope = f.IsError || o.IsError, f.InScope && o.InScope
	}
	if !f.IsError {
		return BlockerCandidate{}, fmt.Errorf("%q is a warning, which blocks nothing", ref)
	}
	if !f.InScope {
		return BlockerCandidate{}, fmt.Errorf("%q is outside this plan's scope: it is on no contract this component owns or calls, and in no use case it takes part in", ref)
	}
	if _, mine := f.Owner.(testplan.ThisPlan); mine {
		return BlockerCandidate{}, fmt.Errorf("%q is the plan's own finding, which only the plan can clear", ref)
	}
	return f, nil
}

// blockerRefList is the run's Error finding references, capped at maxBlockerRefsListed, or "none".
func blockerRefList(run []BlockerCandidate) string {
	var refs []string
	for _, f := range run {
		if f.IsError && f.InScope && !slices.Contains(refs, f.Ref) {
			refs = append(refs, f.Ref)
		}
	}
	if len(refs) == 0 {
		return "none"
	}
	if n := len(refs); n > maxBlockerRefsListed {
		return strings.Join(refs[:maxBlockerRefsListed], "; ") + fmt.Sprintf("; and %d more", n-maxBlockerRefsListed)
	}
	return strings.Join(refs, "; ")
}

// routeSelf is the contract RouteByOwner compares a detailed-design owner with: the owner's own
// contract when it is one of the reporting component's facets (its own design), else the reported
// contract.
func routeSelf(o testplan.Owner, own []string, reported string) string {
	if d, ok := o.(testplan.DetailedDesign); ok && slices.Contains(own, d.Component) {
		return d.Component
	}
	return reported
}

// OverlayOwn is main with only componentID's own work taken from branch: its contracts (its key and
// every facet filed as its), and its test plans and UI designs under those keys. Every other slot — a
// peer's contract, the System, the use cases — stays main's. It is the document the delivery Manager
// admits a plan blocker over: the reporting job may write its branch copy of anything, so a finding a
// peer's or an upstream artifact owns must be raised by the committed artifact, not by an edit on the
// branch, while the component's own design is judged as the job left it. main is not modified.
//
// What is "own" is main's word alone: main's System key for the component and the facets main files
// under it. The branch can re-file a peer's contract as its facet or change the component's
// contractKey in its System copy, and neither may widen the set. A key comes from the branch only when
// main holds no contract under it at all and the branch files it under this component (a genuinely
// new facet of its own); a key main holds under another owner never does.
func OverlayOwn(main, branch Project, componentID string) Project {
	out := main
	own := map[string]bool{}
	for _, k := range ComponentContracts(&main, componentID) {
		own[k] = true
	}
	mainKey, keyed := ContractKeyOf(&main, componentID)
	for k, sc := range branch.ServiceContracts {
		if _, onMain := main.ServiceContracts[k]; onMain || own[k] {
			continue
		}
		if sc.Component == componentID || (keyed && sc.Component == mainKey) {
			own[k] = true
		}
	}
	out.ServiceContracts = overlayKeys(main.ServiceContracts, branch.ServiceContracts, own)
	if main.PhaseArtifacts != nil || branch.PhaseArtifacts != nil {
		var mainPA, branchPA PhaseArtifacts
		if main.PhaseArtifacts != nil {
			mainPA = *main.PhaseArtifacts
		}
		if branch.PhaseArtifacts != nil {
			branchPA = *branch.PhaseArtifacts
		}
		pa := mainPA
		pa.TestPlan = overlayKeys(mainPA.TestPlan, branchPA.TestPlan, own)
		pa.UIDesign = overlayKeys(mainPA.UIDesign, branchPA.UIDesign, own)
		out.PhaseArtifacts = &pa
	}
	return out
}

// overlayKeys is a copy of base whose own keys take over's value (or are absent when over has none).
func overlayKeys[V any](base, over map[string]V, own map[string]bool) map[string]V {
	if base == nil && over == nil {
		return nil
	}
	out := make(map[string]V, len(base))
	for k, v := range base {
		if !own[k] {
			out[k] = v
		}
	}
	for k, v := range over {
		if own[k] {
			out[k] = v
		}
	}
	return out
}

// WithPlan is raw with fill filed as the plan of key, exactly as given: under
// phaseArtifacts.acceptancePlan for the acceptance plan, else phaseArtifacts.testPlan[key]. The fill is
// not decoded here: a fill that does not decode is the gate's to report, hole by hole (Check's phase 1).
// The plan gate, the plan blocker's admission and its re-admission all put a plan in a document this way.
func WithPlan(raw []byte, key string, fill json.RawMessage) ([]byte, error) {
	if p := bytes.TrimSpace(fill); len(p) == 0 || p[0] != '{' {
		return nil, fmt.Errorf("the plan must be a JSON object, the fill of the %s plan form", key)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("the committed project state does not decode: %w", err)
	}
	var pa map[string]json.RawMessage
	if r, ok := doc["phaseArtifacts"]; ok && string(r) != "null" {
		if err := json.Unmarshal(r, &pa); err != nil {
			return nil, fmt.Errorf("the committed phaseArtifacts do not decode: %w", err)
		}
	}
	if pa == nil {
		pa = map[string]json.RawMessage{}
	}
	if key == testplan.AcceptanceKey {
		pa["acceptancePlan"] = fill
	} else {
		var plans map[string]json.RawMessage
		if r, ok := pa["testPlan"]; ok && string(r) != "null" {
			if err := json.Unmarshal(r, &plans); err != nil {
				return nil, fmt.Errorf("the committed test plans do not decode: %w", err)
			}
		}
		if plans == nil {
			plans = map[string]json.RawMessage{}
		}
		plans[key] = fill
		b, err := json.Marshal(plans)
		if err != nil {
			return nil, err
		}
		pa["testPlan"] = b
	}
	b, err := json.Marshal(pa)
	if err != nil {
		return nil, err
	}
	doc["phaseArtifacts"] = b
	return json.Marshal(doc)
}

// AdmitPlanBlocker re-derives a plan blocker over raw, the whole document (with the offered plan in it,
// for the verb; main overlaid with the reporting component's own work from its branch, OverlayOwn, for
// the delivery Manager): validate.Run's typed
// findings, admitted and routed by AdmitBlockerRefs. The verb and the Manager both call it, so a report
// the Manager acts on is one the gates admit now, whatever the branch document claims its route is.
// The document's rule waivers apply to the design findings only (ApplyRuleWaivers, read on today): a
// design finding they downgrade blocks nothing, and a platform-owned one is never waived. The reported
// plan's own findings are never waived: a waiver covers committed state, never a plan being written
// (ruling 2 of Task 6.12).
//
// A reference naming a DISC/separate or DISC/kill at a hole of the plan is a claim that no honest fill
// meets it (RUN-050 F3), judged by the platform (claim.Judge, testplan.ClaimNoHonestFill) over the
// document's plan of contract: refused with a counter-example, the report is refused with a
// HonestFillRefusal; admitted (or a refused counter-example disputed, claim.Dispute), the claimed finding
// is routed as a platform stop. When the design gates answer the claim with findings of the contract, the
// report that names those findings beside the claim is admitted: they and the claim are routed by their
// owners (routeDesignClaims), whether or not this run raises them. Only the claimed findings of the plan's
// own no longer refuse the report.
//
// A reference "FORM-GAP/<need>@hole <id>" or "FORM-GAP/principal@form" is a claim that the contract's plan
// form cannot express the truthful answer (BENCH-0A07): the hole does not accept the fill kind the plan
// needs, or the form offers no principal holes. It is verified against that form (testplan.Form), never
// disputed: true, it is routed as a platform stop; false, the report is refused.
func AdmitPlanBlocker(raw []byte, o validate.Options, today time.Time, componentID, contract string, refs []string, claim PlanBlockerClaim) ([]PlanBlockerFinding, error) {
	claimed, design, err := judgeClaims(raw, contract, refs, claim)
	if err != nil {
		return nil, err
	}
	cands, own, err := blockerRun(raw, o, today, componentID, contract)
	if err != nil {
		return nil, err
	}
	if err := routeDesignClaims(raw, componentID, contract, own, refs, design, claimed); err != nil {
		return nil, err
	}
	if err := judgeFormGaps(raw, contract, refs, claimed); err != nil {
		return nil, err
	}
	var rest []string
	for _, ref := range refs {
		if _, isClaim := claimed[strings.TrimSpace(ref)]; !isClaim {
			rest = append(rest, ref)
		}
	}
	named, err := admitBlockerRefs(cands, rest, own, contract, claimed)
	if err != nil {
		return nil, err
	}
	// In the order named, each once.
	byRef := map[string]PlanBlockerFinding{}
	for _, f := range named {
		byRef[f.Ref] = f
	}
	maps.Copy(byRef, claimed)
	var out []PlanBlockerFinding
	for _, raw := range refs {
		if f, ok := byRef[strings.TrimSpace(raw)]; ok {
			out = append(out, f)
			delete(byRef, f.Ref)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the report names no finding; name each blocking finding as <code>@<locus>")
	}
	return out, nil
}

// HonestFillJudge judges a plan's claim that its finding code at hole has no honest fill
// (testplan.ClaimNoHonestFill's shape).
type HonestFillJudge func(p methodcheck.Project, contract string, plan json.RawMessage, code string, hole testplan.HoleID) (testplan.HonestFillVerdict, error)

// PlanBlockerClaim is how AdmitPlanBlocker judges a no-honest-fill claim: Judge (nil:
// testplan.ClaimNoHonestFill, the platform's own), the report's Dispute of a refused counter-example
// ("" for none), and the reporting Activity, whose ledger row says which rung of the ladder a dispute
// is on (DesignEscalated).
type PlanBlockerClaim struct {
	Judge    HonestFillJudge
	Dispute  string
	Activity string
}

// PlanDefectEscalationRole marks the verdict of the system-authored send-back round the delivery
// Manager opens on a component's design gate when it climbs the ladder (a repeated upheld plan defect,
// RUN-053; a disputed no-honest-fill claim, RUN-056). It is what the ladder counts.
const PlanDefectEscalationRole = "plan-defect-escalation"

// DesignEscalated reports whether row holds a sent-back round on gate (the gate judging the component's
// detailed design) carrying an escalation verdict: the design was already re-opened up the ladder, so a
// repeat is the platform's.
func DesignEscalated(row ActivityExecution, gate string) bool {
	for _, r := range row.Reviews {
		if string(r.TaskID) == gate && r.Outcome == RoundSentBack && slices.ContainsFunc(r.Verdicts,
			func(v ReviewVerdict) bool { return v.ReviewerRole == PlanDefectEscalationRole }) {
			return true
		}
	}
	return false
}

// HonestFillRefusal is a refused no-honest-fill claim: the report files nothing, and the agent goes on
// in the same episode, with the counter-example to adopt (or dispute) or the design findings to report.
type HonestFillRefusal struct {
	Ref     string
	Verdict testplan.HonestFillVerdict
	// Missing is, when the design gates answered the claim, the design findings' references the report
	// did not name beside it.
	Missing []string
}

func (e *HonestFillRefusal) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "the claim that no honest fill meets %s is %s. Nothing was filed.", e.Ref, e.Verdict.Reason)
	if len(e.Verdict.DesignFindings) > 0 {
		b.WriteString(" Call reportPlanBlocker again naming " + e.Ref + " together with these design findings, each exactly as written: ")
		b.WriteString(strings.Join(e.Missing, "; "))
		b.WriteString(". The claim and they are then routed to the findings' owners (the design is re-opened); the claimed finding no longer refuses the report.")
		return b.String()
	}
	ce, err := json.Marshal(e.Verdict.CounterExample)
	if err != nil {
		ce = []byte(err.Error())
	}
	b.WriteString(" The counter-example, the platform witness's fills of the scenarios involved, by hole: ")
	b.Write(ce)
	b.WriteString(". If those fills are honest for their paths, adopt them and check again. If one contradicts its path's labels or the contract, " +
		"call reportPlanBlocker again with the same finding and a dispute stating where (cite the label or the contract text): " +
		"a disputed claim goes to this component's design first (the contract or a use case may contradict the other), and to the platform only if the same dispute comes back after that; never a pass.")
	return b.String()
}

// findingRefs is each finding as "<code>@<location section>", the reference a report names it by.
func findingRefs(fs []testplan.Finding) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		section := ""
		if l := f.ToMethodcheck().Location; l != nil {
			section = l.Section
		}
		out = append(out, strings.TrimSpace(f.Code+"@"+section))
	}
	return out
}

// claimHolePrefix is the location section of a finding at a hole ("hole <id>").
const claimHolePrefix = "hole "

// ClaimOf is the code and hole of ref when it names a claimable finding (DISC/separate or DISC/kill at a
// hole), ok false otherwise.
func ClaimOf(ref string) (code string, hole testplan.HoleID, ok bool) {
	code, section, found := strings.Cut(strings.TrimSpace(ref), "@")
	if !found || (code != testplan.CodeDiscSeparateFill && code != testplan.CodeDiscKill) {
		return "", "", false
	}
	h, isHole := strings.CutPrefix(section, claimHolePrefix)
	if !isHole || strings.TrimSpace(h) == "" {
		return "", "", false
	}
	return code, testplan.HoleID(h), true
}

// judgeClaims judges every claim refs make over raw's plan of contract, each once: the admitted ones
// (and the disputed counter-examples) by reference, routed as the platform's; the ones the design gates
// answer, by reference, with that verdict (routeDesignClaims routes them); or the first refusal.
func judgeClaims(raw []byte, contract string, refs []string, claim PlanBlockerClaim) (map[string]PlanBlockerFinding, map[string]testplan.HonestFillVerdict, error) {
	judge := claim.Judge
	if judge == nil {
		judge = testplan.ClaimNoHonestFill
	}
	out := map[string]PlanBlockerFinding{}
	design := map[string]testplan.HonestFillVerdict{}
	var p methodcheck.Project
	decoded := false
	for _, r := range refs {
		ref := strings.TrimSpace(r)
		code, hole, ok := ClaimOf(ref)
		_, seen := out[ref]
		if _, judged := design[ref]; !ok || seen || judged {
			continue
		}
		if !decoded {
			var has bool
			var err error
			if p, has, err = methodcheck.DecodeProject(raw); err != nil {
				return nil, nil, fmt.Errorf("the document does not decode for the claim on %s: %w", ref, err)
			}
			if !has {
				return nil, nil, fmt.Errorf("no project document to judge the claim on %s over", ref)
			}
			decoded = true
		}
		var plan json.RawMessage
		if p.PhaseArtifacts != nil {
			plan = p.PhaseArtifacts.TestPlan[contract]
		}
		v, err := judge(p, contract, plan, code, hole)
		if err != nil {
			return nil, nil, fmt.Errorf("the claim on %s: %w", ref, err)
		}
		dispute := strings.TrimSpace(claim.Dispute)
		switch {
		case v.Admitted:
			out[ref] = PlanBlockerFinding{Ref: ref, Message: v.Finding.Code + " at " + ref + ": " + v.Finding.Message() + " (" + TypedFindingText(v.Finding) + ")",
				Route: RouteByOwner(contract, v.Finding.Owner())}
		case len(v.DesignFindings) > 0:
			design[ref] = v
		case dispute == "":
			return nil, nil, &HonestFillRefusal{Ref: ref, Verdict: v}
		default:
			f, err := disputedFinding(raw, contract, code, ref, hole, v, dispute, claim.Activity)
			if err != nil {
				return nil, nil, err
			}
			out[ref] = f
		}
	}
	return out, design, nil
}

// The form-gap claim's grammar: formGapPrefix, the fill kind the plan needs, then "@hole <id>" or, for
// the principal holes a form lacks altogether, "@form".
const (
	formGapPrefix  = "FORM-GAP/"
	formGapAtForm  = "form"
	formGapGrammar = "a form gap is named FORM-GAP/<need>@hole <hole id>, or FORM-GAP/principal@form for a form that offers no principal holes"
)

// judgeFormGaps adds to claimed the finding of every form-gap claim refs make over raw's form of
// contract, or refuses the report at the first false one.
func judgeFormGaps(raw []byte, contract string, refs []string, claimed map[string]PlanBlockerFinding) error {
	for _, r := range refs {
		ref := strings.TrimSpace(r)
		if !strings.HasPrefix(ref, formGapPrefix) {
			continue
		}
		p, has, err := methodcheck.DecodeProject(raw)
		if err != nil {
			return fmt.Errorf("the document does not decode for the claim on %s: %w", ref, err)
		}
		if !has {
			return fmt.Errorf("no project document to judge the claim on %s over", ref)
		}
		f, err := formGapFinding(p, contract, ref)
		if err != nil {
			return fmt.Errorf("the claim on %s: %w", ref, err)
		}
		claimed[ref] = f
	}
	return nil
}

// formGapFinding verifies the form-gap claim ref against contract's plan form over p, and is the
// Platform-owned finding it becomes, or why the claim is false.
func formGapFinding(p methodcheck.Project, contract, ref string) (PlanBlockerFinding, error) {
	text, locus, found := strings.Cut(strings.TrimPrefix(ref, formGapPrefix), "@")
	id, atHole := strings.CutPrefix(locus, claimHolePrefix)
	need := testplan.FillKind(text)
	if !found || (locus != formGapAtForm && (!atHole || strings.TrimSpace(id) == "")) {
		return PlanBlockerFinding{}, errors.New(formGapGrammar)
	}
	if locus == formGapAtForm && need != testplan.FillPrincipal {
		return PlanBlockerFinding{}, fmt.Errorf("only the principal holes are claimed of a whole form: %s", formGapGrammar)
	}
	if !slices.Contains(fillKinds(), need) {
		return PlanBlockerFinding{}, fmt.Errorf("%q is not a fill kind; the fill kinds are %s", text, joinFillKinds(fillKinds()))
	}
	form, err := testplan.Form(p, contract)
	if err != nil {
		return PlanBlockerFinding{}, fmt.Errorf("the plan form of %s cannot be derived from the committed design: %w", contract, err)
	}
	var what, capability string
	if locus == formGapAtForm {
		if len(form.Principals) > 0 {
			return PlanBlockerFinding{}, fmt.Errorf("the plan form of %s offers principal holes (%s): declare the principals and run each step as one",
				contract, form.Principals[0].ID)
		}
		what, capability = "offers no principal holes", "principal holes in the test plan form"
	} else {
		accepts, ok := formAccepts(form)[testplan.HoleID(id)]
		if !ok {
			return PlanBlockerFinding{}, fmt.Errorf("the plan form of %s has no hole %q: name a hole by the id getTestPlanForm gives it", contract, id)
		}
		if slices.Contains(accepts, need) {
			return PlanBlockerFinding{}, fmt.Errorf("hole %q of the plan form of %s accepts %s (it accepts: %s), so the form is not the gap",
				id, contract, need, joinFillKinds(accepts))
		}
		what = fmt.Sprintf("offers no %s answer at hole %s, which accepts only %s", need, id, joinFillKinds(accepts))
		capability = "a " + string(need) + " answer in the test plan form"
	}
	owner := testplan.Platform{Capability: capability}
	return PlanBlockerFinding{Ref: ref, Route: RouteByOwner(contract, owner), Message: fmt.Sprintf(
		"%s: the plan form of %s %s (owner: %s)", ref, contract, what, FindingOwnerText(owner))}, nil
}

// fillKinds is every fill kind of the plan form.
func fillKinds() []testplan.FillKind {
	return []testplan.FillKind{testplan.FillLiteral, testplan.FillRef, testplan.FillOmit, testplan.FillReturns, testplan.FillFails,
		testplan.FillSucceeds, testplan.FillChoose, testplan.FillPrincipal, testplan.FillUIActions, testplan.FillUIObservations,
		testplan.FillSetup, testplan.FillEnv, testplan.FillSubjects}
}

func joinFillKinds(ks []testplan.FillKind) string {
	out := make([]string, len(ks))
	for i, k := range ks {
		out[i] = string(k)
	}
	return strings.Join(out, ", ")
}

// formAccepts is, by hole id, the fill kinds every hole of the form accepts: the form's own, each
// scenario's and each option's. An id that appears twice (alternatives of a choice) accepts both.
func formAccepts(f testplan.PlanForm) map[testplan.HoleID][]testplan.FillKind {
	out := map[testplan.HoleID][]testplan.FillKind{}
	var add func(holes ...testplan.Hole)
	add = func(holes ...testplan.Hole) {
		for _, h := range holes {
			if h.ID == "" {
				continue
			}
			for _, k := range h.Accepts {
				if !slices.Contains(out[h.ID], k) {
					out[h.ID] = append(out[h.ID], k)
				}
			}
			for _, o := range h.Options {
				add(o.Holes...)
			}
		}
	}
	add(f.Principals...)
	add(f.Subjects)
	for _, o := range f.Catalog {
		add(o.Holes...)
	}
	for _, s := range f.Scenarios {
		add(s.Setup, s.Env)
		add(s.Pre...)
		if s.Browser != nil {
			add(*s.Browser)
		}
		for _, st := range s.Steps {
			add(st.Inputs...)
			add(st.Expect)
			add(st.Replies...)
			if st.Effect != nil {
				add(*st.Effect)
			}
		}
	}
	return out
}

// disputedFinding is a disputed counter-example's finding, with the counter-example and the rebuttal in
// its message. The ladder (RUN-056): a dispute is first the component's design's to hear (a contract that
// contradicts its use case is the common cause), and the platform's only once the design was re-opened
// for it and the same dispute came back (disputeEscalated).
func disputedFinding(raw []byte, contract, code, ref string, hole testplan.HoleID, v testplan.HonestFillVerdict, dispute, activity string) (PlanBlockerFinding, error) {
	ce, err := json.Marshal(v.CounterExample)
	if err != nil {
		return PlanBlockerFinding{}, fmt.Errorf("the claim on %s: render the counter-example: %w", ref, err)
	}
	var owner testplan.Owner = testplan.DetailedDesign{Component: contract}
	if disputeEscalated(raw, activity) {
		owner = testplan.Platform{Capability: "an honest fill of " + code + " at " + string(hole) + " (disputed counter-example)"}
	}
	return PlanBlockerFinding{Ref: ref, Route: RouteByOwner(contract, owner), Message: fmt.Sprintf(
		"%s at %s: the plan claims no honest fill meets it; the platform %s The counter-example: %s. The plan's dispute: %s (owner: %s)",
		testplan.CodeDiscNoHonestFill, ref, v.Reason, ce, dispute, FindingOwnerText(owner))}, nil
}

// disputeEscalated is DesignEscalated over raw's ledger row of activity, on the gate that judges a
// detailed design: whether a dispute is on the ladder's platform rung. A document that does not decode, or
// names no activity, is on the first rung.
func disputeEscalated(raw []byte, activity string) bool {
	if activity == "" {
		return false
	}
	p, ok, err := DecodeProjectJSON(raw, "")
	if err != nil || !ok {
		return false
	}
	return DesignEscalated(p.ActivityExecution[activity], firstReviewGateOf(lifecycleArtifactDetailedDesign))
}

// routeDesignClaims routes each claim the design gates answered (design, by the claim's reference) by
// those design findings' owners, into claimed. Every design finding the verdict names must be named by
// the report beside the claim, else the claim is refused naming the missing references. Each is routed
// by its owner as the run's own candidates are (BlockerCandidates: mirrored; routeSelf), but taken from
// the verdict rather than the run, since the gates may raise it at another scope; the platform named
// them, so they are Errors in the plan's scope. The claim takes its first design finding's route.
func routeDesignClaims(raw []byte, componentID, contract string, own, refs []string, design map[string]testplan.HonestFillVerdict, claimed map[string]PlanBlockerFinding) error {
	if len(design) == 0 {
		return nil
	}
	p, ok, err := DecodeProjectJSON(raw, "")
	if err != nil {
		return fmt.Errorf("the document does not decode for the design findings of a claim: %w", err)
	}
	if !ok {
		return fmt.Errorf("no project document to route the design findings of a claim over")
	}
	named := map[string]bool{}
	for _, r := range refs {
		named[strings.TrimSpace(r)] = true
	}
	for _, r := range refs {
		ref := strings.TrimSpace(r)
		v, isDesign := design[ref]
		if _, done := claimed[ref]; !isDesign || done {
			continue
		}
		routed, err := routeDesignFindings(&p, componentID, contract, own, ref, v, named)
		if err != nil {
			return err
		}
		maps.Copy(claimed, routed)
	}
	return nil
}

// routeDesignFindings is routeDesignClaims for the one claim ref the verdict v answered with design
// findings: the claim and every design finding, routed, by reference.
func routeDesignFindings(p *Project, componentID, contract string, own []string, ref string, v testplan.HonestFillVerdict, named map[string]bool) (map[string]PlanBlockerFinding, error) {
	drefs := findingRefs(v.DesignFindings)
	var missing []string
	for _, d := range drefs {
		if !named[d] && !slices.Contains(missing, d) {
			missing = append(missing, d)
		}
	}
	if len(missing) > 0 {
		return nil, &HonestFillRefusal{Ref: ref, Verdict: v, Missing: missing}
	}
	cands := BlockerCandidates(p, componentID, v.DesignFindings)
	byRef := map[string][]BlockerCandidate{}
	for i := range cands {
		cands[i].IsError, cands[i].InScope = true, true
		byRef[cands[i].Ref] = append(byRef[cands[i].Ref], cands[i])
	}
	out := map[string]PlanBlockerFinding{}
	var first OwnerRoute
	for _, d := range drefs {
		f, err := oneCandidate(byRef[d], d, cands)
		if err != nil {
			return nil, err
		}
		route := RouteByOwner(routeSelf(f.Owner, own, contract), f.Owner)
		if first == nil {
			first = route
		}
		out[d] = PlanBlockerFinding{Ref: d, Message: f.Text, Route: route}
	}
	out[ref] = PlanBlockerFinding{Ref: ref, Route: first, Message: ref + ": the plan claims no honest fill meets it, and the design gates answer that " +
		contract + " admits no legal plan until " + strings.Join(slices.Compact(slices.Clone(drefs)), "; ") + " clear; routed with them, by their owners"}
	return out, nil
}

// blockerRun is the candidates a plan blocker of contract is admitted over (AdmitPlanBlocker): the
// whole-document run's design findings, waived by the document's rule waivers read on today, and the
// plan's own findings, never waived; and the reporting component's contracts.
func blockerRun(raw []byte, o validate.Options, today time.Time, componentID, contract string) ([]BlockerCandidate, []string, error) {
	p, ok, err := DecodeProjectJSON(raw, "")
	if err != nil {
		return nil, nil, fmt.Errorf("the document does not decode: %w", err)
	}
	if !ok {
		return nil, nil, fmt.Errorf("no project document")
	}
	own := ComponentContracts(&p, componentID)
	if contract != testplan.AcceptanceKey && !slices.Contains(own, contract) {
		return nil, nil, fmt.Errorf("contract %q is not one of component %s's contracts: %s", contract, componentID, strings.Join(own, ", "))
	}
	r, err := validate.Run(raw, o)
	if err != nil {
		return nil, nil, fmt.Errorf("the Method coherence check failed: %w", err)
	}
	// The design findings, and the reported plan's own: a platform gap there (a generator that cannot
	// emit the plan) is a blocker, and one the plan owns refuses the report.
	fs := append(slices.Clone(r.Plan), r.Plans[contract]...)
	cands := BlockerCandidates(&p, componentID, fs)
	flat := make([]methodcheck.Finding, len(fs))
	typed := make([]*testplan.Finding, len(fs))
	for i := range fs {
		flat[i], typed[i] = fs[i].ToMethodcheck(), &fs[i]
	}
	design := len(r.Plan)
	waived := ApplyRuleWaivers(p.RuleWaivers, today, flat[:design], typed[:design])
	for i, f := range append(waived, flat[design:]...) {
		cands[i].IsError = f.Severity == methodcheck.SeverityError
		if contract == testplan.AcceptanceKey {
			// The acceptance plan walks every use case's residual, so no design finding is out of its reach.
			cands[i].InScope = true
		}
	}
	return cands, own, nil
}

// PlanBlockers is every finding of the whole-document run over raw (the document with the plan in it)
// that this plan does not own and that blocks it: an Error, in the plan's scope, whose reference names
// findings of one owner. It is exactly what AdmitBlockerRefs admits by reference, once per reference,
// in run order, so checkTestPlan can print the references reportPlanBlocker accepts. It does not judge
// the plan: the plan's own findings are its gate's.
func PlanBlockers(raw []byte, o validate.Options, today time.Time, componentID, contract string) ([]BlockerCandidate, error) {
	run, _, err := blockerRun(raw, o, today, componentID, contract)
	if err != nil {
		return nil, err
	}
	byRef := map[string][]BlockerCandidate{}
	var order []string
	for _, f := range run {
		if _, seen := byRef[f.Ref]; !seen {
			order = append(order, f.Ref)
		}
		byRef[f.Ref] = append(byRef[f.Ref], f)
	}
	var out []BlockerCandidate
	for _, ref := range order {
		if f, err := oneCandidate(byRef[ref], ref, run); err == nil {
			out = append(out, f)
		}
	}
	return out, nil
}

// GateValidateOptions is what every enforcement point tells framework-go/validate about the platform:
// the surfaces it generates (the methodcheck options), and phase 7 of every plan's check
// (testgen.Tier1: lower, emit and typecheck the fill). The state tool's gates and the delivery
// Manager's re-admission of a plan blocker take the same options, so they judge a document alike.
func GateValidateOptions() validate.Options {
	return validate.Options{Method: methodcheck.ValidateOptions{SupportedSurfaces: appgen.SupportedSurfaces()}, Tier1: testgen.Tier1}
}

// ReviewGateOf is the review task of lc that judges a dispatch producing artifactKind, "" when lc
// has none.
func ReviewGateOf(lc methodassets.Lifecycle, artifactKind string) string {
	for _, d := range lc.Tasks {
		if d.Kind != methodassets.LifecycleTaskDispatch || d.ArtifactKind != artifactKind {
			continue
		}
		for _, r := range lc.Tasks {
			if r.Kind == methodassets.LifecycleTaskReview && r.Reviews == d.ID {
				return r.ID
			}
		}
	}
	return ""
}

// firstReviewGateOf is ReviewGateOf over every lifecycle of the method assets, in their order.
func firstReviewGateOf(artifactKind string) string {
	for _, lc := range methodassets.Lifecycles() {
		if g := ReviewGateOf(lc, artifactKind); g != "" {
			return g
		}
	}
	return ""
}

// IsTestPlanTask reports whether the lifecycle task drafts a test plan (an stp).
func IsTestPlanTask(t methodassets.LifecycleTask) bool {
	return t.Kind == methodassets.LifecycleTaskDispatch && t.ArtifactKind == lifecycleArtifactSTP
}

// ReopensTestPlan reports whether t's send-back route re-opens a test plan: its sendsBackTo gate
// judges a task that drafts one. Integration's route does (sendsBackTo stpReview); the stp's own
// does not (sendsBackTo designReview re-opens the detailed design), and only an admitted plan
// blocker takes that one. The two generic send-back paths — a reported plan defect and a refused
// plan's generation — are keyed by it (preflight F-16).
func ReopensTestPlan(lc methodassets.Lifecycle, t methodassets.LifecycleTask) bool {
	if t.SendsBackTo == "" {
		return false
	}
	for _, gate := range lc.Tasks {
		if gate.ID != t.SendsBackTo || gate.Reviews == "" {
			continue
		}
		for _, judged := range lc.Tasks {
			if judged.ID == gate.Reviews {
				return IsTestPlanTask(judged)
			}
		}
	}
	return false
}

// RouteByOwner is where a finding owned by o is routed when the test plan of the contract self
// reports it as a blocker (SPEC §9):
//
//   - DetailedDesign{self}: SendBackToDesign — the stp's own send-back route (stp.sendsBackTo);
//   - DetailedDesign{c′}: ReopenPeerDesign — c′'s design review re-opens and the stp is parked
//     behind that gate until it passes again;
//   - Architecture / UseCases: UpstreamDefectRoute naming the design-rail gate that judges the
//     System / the core use cases;
//   - Platform{cap}: PlatformStop — the task stops, no attempt is consumed.
//
// ThisPlan has no route: the plan's own fill clears it, and a blocker naming one is never admitted,
// so RouteByOwner returns nil for it.
func RouteByOwner(self string, o testplan.Owner) OwnerRoute {
	switch v := o.(type) {
	case testplan.DetailedDesign:
		if v.Component == self {
			return &SendBackToDesign{Component: v.Component}
		}
		return &ReopenPeerDesign{Component: v.Component, Park: firstReviewGateOf(lifecycleArtifactDetailedDesign)}
	case testplan.Architecture:
		return &UpstreamDefectRoute{Gate: firstReviewGateOf(lifecycleArtifactSystem)}
	case testplan.UseCases:
		return &UpstreamDefectRoute{Gate: firstReviewGateOf(lifecycleArtifactCoreUseCases)}
	case testplan.Platform:
		return &PlatformStop{Capability: v.Capability}
	case testplan.ThisPlan:
		return nil
	}
	return nil
}

// UpstreamDefectReport is one design draft's report that an UPSTREAM artifact is defective:
// committed nodes that have no call to make (unrealizable nodes) and/or core-use-case rule
// findings no System can discharge (RUN-030). The architecture draft could not honestly
// realize them, so the use-case model, not the architecture, is what is wrong (system-architect ruling on
// FIX-044). An allegation and nothing more: it writes no upstream slot. The Manager admits it
// mechanically and re-opens the upstream gate's judged pair, so the amendment goes through
// that gate's critique and human commit. The agent names Gate, NodeRefs and Rationale; the
// verb stamps the rest, so an agent cannot report for another attempt.
type UpstreamDefectReport struct {
	// ID is "<revision>:<activityType>:<gate>", so a repeat under one attempt replaces.
	ID       string `json:"id"`
	Activity string `json:"activity"`
	Task     string `json:"task"`
	Revision string `json:"revision"`
	// ActivityType and Gate are the route the reporting task's lifecycle declares.
	ActivityType string            `json:"activityType"`
	Gate         string            `json:"gate"`
	NodeRefs     []UpstreamNodeRef `json:"nodeRefs,omitempty"`
	// RuleFindings are the core-use-case rule findings the report names (UpstreamRuleRef):
	// the second class of upstream defect, beside the unrealizable nodes.
	RuleFindings []UpstreamRuleRef `json:"ruleFindings,omitempty"`
	Rationale    string            `json:"rationale"`
}

// UpstreamRuleRef names one core-use-case rule finding a design draft's refusal reported: the
// rule, the use case (by name or id) and, for a path finding, the scenario. Finding is the
// refusal's own message, which the verb stamps (StampUpstreamRuleRefs): the agent never
// supplies it, and admission holds that it is there.
type UpstreamRuleRef struct {
	RuleID   string `json:"ruleId"`
	UseCase  string `json:"useCase"`
	Scenario string `json:"scenario,omitempty"`
	Finding  string `json:"finding,omitempty"`
}

// UpstreamDefect is one admitted defect of a report: an unrealizable node, or a core-use-case
// rule finding no System can discharge.
//
//sumtype:decl
type UpstreamDefect interface {
	upstreamDefect()
}

// UnrealizableNode is the node class of UpstreamDefect.
type UnrealizableNode struct{ UpstreamNode }

// UseCaseRuleFinding is the rule class of UpstreamDefect, resolved: the use case by id and name.
type UseCaseRuleFinding struct {
	RuleID      string
	UseCaseID   string
	UseCaseName string
	Scenario    string
	Finding     string
}

func (UnrealizableNode) upstreamDefect()   {}
func (UseCaseRuleFinding) upstreamDefect() {}

// UpstreamNodeRef names one activity-diagram node of a committed use case: the use case by
// its name or id, the node by its id.
type UpstreamNodeRef struct {
	UseCase string `json:"useCase"`
	Node    string `json:"node"`
}

// UpstreamNode is one admitted node reference, resolved: what the reader of the send-back sees.
type UpstreamNode struct {
	UseCaseID   string
	UseCaseName string
	NodeID      string
	Kind        string
	Label       string
}

// UpsertUpstreamDefect files r under its id: a repeat under one attempt replaces the earlier.
func UpsertUpstreamDefect(p *Project, r UpstreamDefectReport) {
	i := slices.IndexFunc(p.UpstreamDefects, func(o UpstreamDefectReport) bool { return o.ID == r.ID })
	if i >= 0 {
		p.UpstreamDefects[i] = r
		return
	}
	p.UpstreamDefects = append(p.UpstreamDefects, r)
}

// UpstreamDefectID is the id a report made under revision against route is filed under.
func UpstreamDefectID(revision string, route methodassets.UpstreamRoute) string {
	return revision + ":" + route.ActivityType + ":" + route.Gate
}

// UpstreamRouteOf returns the route an activity's task declares to gate, or why it has none.
func UpstreamRouteOf(p *Project, activity, task, gate string) (methodassets.UpstreamRoute, error) {
	lc, err := ActivityLifecycle(p, activity)
	if err != nil {
		return methodassets.UpstreamRoute{}, err
	}
	for _, t := range lc.Tasks {
		if t.ID != task {
			continue
		}
		var gates []string
		for _, r := range t.SendsUpstreamTo {
			if r.Gate == gate {
				return r, nil
			}
			gates = append(gates, r.ActivityType+"."+r.Gate)
		}
		if len(gates) == 0 {
			return methodassets.UpstreamRoute{}, fmt.Errorf("task %s of activity %s declares no upstream route: fix this artifact yourself", task, activity)
		}
		return methodassets.UpstreamRoute{}, fmt.Errorf("task %s of activity %s may report only to %s, not to %q", task, activity, strings.Join(gates, ", "), gate)
	}
	return methodassets.UpstreamRoute{}, fmt.Errorf("activity %s's lifecycle has no task %q", activity, task)
}

// upstreamMustRealize reports whether an upstream defect may name a node of kind k: only the
// kinds the architecture must realize with a call (methodcheck's CC-COVERAGE class). A note, a
// decision or a merge carries no realization obligation, so nothing about it can block a chain.
func upstreamMustRealize(k ActivityNodeKind) bool {
	switch k {
	case NodeAction, NodeTimeEvent, NodeAcceptEvent:
		return true
	case NodeStart, NodeDecision, NodeMerge, NodeFork, NodeJoin, NodeEnd, NodeSwimLane, NodeNote,
		NodeLoop, NodeSwitch, NodeGoto, NodeInterruptEdge, NodeSendSignal:
		return false
	}
	return false
}

// AdmitUpstreamDefects is the mechanical admission of a report against the artifact the route's
// gate judges, as p has it committed. Every node reference must resolve to a node of a
// committed use case, of a kind a call chain must realize (the kind is kept). A rule reference is admitted only when its rule is a
// core-use-case rule, its use case resolves in the committed core use cases and the verb's
// stamp (Finding) is present. At least one reference in all, and none repeats: a node by
// use case and node, a rule by rule, use case and scenario.
func AdmitUpstreamDefects(p *Project, route methodassets.UpstreamRoute, nodes []UpstreamNodeRef, rules []UpstreamRuleRef) ([]UpstreamDefect, error) {
	kind, err := upstreamGateKind(route)
	if err != nil {
		return nil, err
	}
	if kind != KindCoreUseCases {
		return nil, fmt.Errorf("gate %s judges %s, which has no use cases to name", route.Gate, kind.WireName())
	}
	if len(nodes)+len(rules) == 0 {
		return nil, fmt.Errorf("name at least one node (nodeRefs) or rule finding (ruleFindings)")
	}
	cuc, err := committedCoreUseCases(p)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]UpstreamDefect, 0, len(nodes)+len(rules))
	for _, ref := range nodes {
		n, err := resolveUpstreamNode(cuc, ref)
		if err != nil {
			return nil, err
		}
		key := "node/" + n.UseCaseID + "/" + n.NodeID
		if seen[key] {
			return nil, fmt.Errorf("node %s/%s is named twice", n.UseCaseID, n.NodeID)
		}
		seen[key] = true
		out = append(out, UnrealizableNode{n})
	}
	for _, ref := range rules {
		if !methodcheck.IsCoreUseCaseRule(methodcheck.RuleID(ref.RuleID)) {
			return nil, fmt.Errorf("%q is not a core-use-case rule (%s)", ref.RuleID, coreUseCaseRuleList())
		}
		uc, err := resolveUpstreamUseCase(cuc, ref.UseCase)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(ref.Finding) == "" {
			return nil, fmt.Errorf("rule finding %s at %q carries no finding: the verb stamps it from the refusal", ref.RuleID, uc.Name)
		}
		key := "rule/" + ref.RuleID + "/" + string(uc.ID) + "/" + ref.Scenario
		if seen[key] {
			return nil, fmt.Errorf("rule finding %s at %s%s is named twice", ref.RuleID, uc.ID, scenarioSuffix(ref.Scenario))
		}
		seen[key] = true
		out = append(out, UseCaseRuleFinding{RuleID: ref.RuleID, UseCaseID: string(uc.ID), UseCaseName: uc.Name, Scenario: ref.Scenario, Finding: ref.Finding})
	}
	return out, nil
}

// Check-result statuses AdmitPlanDefects reads, as the check runner records them.
const (
	checkStatusPass = "pass"
	checkStatusFail = "fail"
	checkStatusSkip = "skip"
)

// DiscriminateCheckID is the check whose log lists, per operation, the operations no scenario
// killed with them nulled or could judge, and the scenarios that failed against their real
// subject: the run records one DiscriminateSurvivor per `TP-DISCRIMINATE <contract> <operation>:
// no scenario kills it (stimulated by …)` line it prints, one DiscriminateUnjudged per
// `TP-DISCRIMINATE <contract> <operation>: unjudged — …` line and one DiscriminateBroken per
// `TP-BROKEN <contract> <scenario>` line. No other check carries any of them but one: a scenario
// result names itself in Broken when it failed on an assertion its component's answer contradicts
// (AdmitPlanDefects' all-red rule).
const DiscriminateCheckID = CheckKindCommand + ":test-discriminate"

// AdmitPlanDefects is the mechanical admission of an integration attempt's plan-defect reports
// against the check run recorded at that attempt (nil = admissible). The agent's claim alone
// never re-opens a plan: the run must agree with it. current digests the reported contracts'
// bindings as they stand; prior are the reports earlier trips upheld or ruled on. The rules:
//
//   - A run is recorded at the report's attempt: nothing else says what failed.
//   - A check that was skipped and is not named is refused: a skip proved nothing about the rest
//     of the plan.
//   - A check that is red and not named is refused, so build, vet, layout and every other
//     scenario are green and the plan is the only thing left to blame. The one exception is
//     command:test-discriminate (RUN-031, RUN-032): it is red when scenarios survived a null
//     subject (RUN-031) or failed against their real subject, a wrong seed or arrange (RUN-032),
//     and the survivors, unjudged operations and broken scenarios are the evidence. A red
//     discriminate check with any is admitted only if its status is fail, every surviving
//     operation is accounted for (a report names one of the holes its line says were expected
//     to kill it, or, when the line names none, one of the scenarios that stimulate it: one
//     assertion is enough to kill it), and every broken scenario, and every broken scenario an unjudged
//     operation names, is a scenario the reports name (an unnamed one is refused, naming it:
//     survivors first, then broken scenarios, then unjudged operations); with none it stays
//     red and not named.
//   - A named check must be a recorded failure: not a timeout or other status, and not a
//     failure with no verdict, which is plumbing the test-engineer cannot fix.
//   - A named scenario that passed is refused, unless it stimulates an operation that survived
//     the discriminate check: such a scenario is green with the operation nulled too, and the
//     log of the discriminate check is the evidence. A broken scenario is not excused: its own
//     check is red, an ordinary named failure.
//   - A named check the run holds no result for is refused.
//   - A reported contract with no green scenario is admitted only when every one of its scenarios
//     ran and failed on an assertion the component's answer contradicts, which the check runner
//     records by naming the scenario in its own result's Broken. A plan-wide mistake (no principal
//     anywhere) looks like that. Anything else there (a panic, a not-implemented or otherwise
//     unexpected error, an unfilled hook, a dial, a timeout, no verdict, a browser scenario, whose
//     failures the runner does not classify) points at wiring or a hook, and is refused. With the
//     rule on red checks above, every such scenario is one a report names a hole of.
//   - An answer an earlier trip upheld, unchanged since, is settled: integration must fix the
//     component.
func AdmitPlanDefects(reports, prior []PlanDefectReport, run *CheckRun, current map[string]string) error {
	if run == nil {
		return errors.New("no check run is recorded at this attempt")
	}
	named := map[string]bool{}
	holes := map[string]bool{} // <contract>:<hole>, every hole a report names
	for _, r := range reports {
		for _, id := range r.Scenarios {
			named[CheckKindScenario+":"+r.Contract+":"+id] = true
		}
		for _, h := range r.Holes {
			holes[r.Contract+":"+h] = true
		}
	}
	reported := maps.Clone(named) // named shrinks as results account for it; survivors are judged against all
	survived := survivorScenarios(run)
	green := map[string]bool{}
	for _, res := range run.Results {
		if res.Status == checkStatusPass && res.Kind == CheckKindScenario {
			if contract := derefString(res.Contract); contract != "" {
				green[contract] = true
			}
		}
		if err := planDefectResultRefusal(res, named, reported, survived, holes); err != nil {
			return err
		}
		delete(named, res.CheckId)
	}
	if len(named) > 0 {
		return errors.New("check(s) " + strings.Join(slices.Sorted(maps.Keys(named)), ", ") + " are named but the run holds no failure for them")
	}
	for _, r := range reports {
		if green[r.Contract] {
			continue
		}
		if err := allRedRefusal(run, r.Contract); err != nil {
			return err
		}
	}
	return planDefectUpheld(reports, prior, current)
}

// allRedRefusal judges a contract none of whose scenarios passed: nil when the run holds a result for
// it and every one is a failure with a verdict that names itself in Broken (AdmitPlanDefects).
func allRedRefusal(run *CheckRun, contract string) error {
	refusal := "every scenario of " + contract + " failed, which points at wiring or a hook rather than at a binding"
	judged := false
	for _, res := range run.Results {
		if res.Kind != CheckKindScenario || derefString(res.Contract) != contract {
			continue
		}
		self := DiscriminateBroken{Contract: contract, Scenario: strings.TrimPrefix(res.CheckId, CheckKindScenario+":"+contract+":")}
		if res.Status != checkStatusFail || (res.NoVerdict != nil && *res.NoVerdict) || !slices.Contains(res.Broken, self) {
			return errors.New(refusal + ": " + res.CheckId + " records no assertion its component's answer contradicts")
		}
		judged = true
	}
	if !judged {
		return errors.New(refusal)
	}
	return nil
}

// survivorScenarios is the scenario check ids of every scenario that stimulates an operation that
// survived the run's discriminate check: each passed with that operation nulled, so is green.
func survivorScenarios(run *CheckRun) map[string]bool {
	survived := map[string]bool{}
	for _, res := range run.Results {
		if res.CheckId != DiscriminateCheckID {
			continue
		}
		for _, s := range res.Survivors {
			for _, scn := range s.Scenarios {
				survived[CheckKindScenario+":"+s.Contract+":"+scn] = true
			}
		}
	}
	return survived
}

// planDefectResultRefusal judges one check's result against what the reports named and what
// survived the discriminate check; holes are the <contract>:<hole> keys the reports name.
func planDefectResultRefusal(res CheckResult, named, reported, survived, holes map[string]bool) error {
	switch {
	case res.Status == checkStatusPass:
		if named[res.CheckId] && !survived[res.CheckId] {
			return errors.New("check " + res.CheckId + " is named but passed")
		}
	case !named[res.CheckId] && res.Status == checkStatusSkip:
		return errors.New("check " + res.CheckId + " was skipped and is not named, so the run does not show the rest of the plan green")
	case !named[res.CheckId]:
		if res.CheckId == DiscriminateCheckID && (len(res.Survivors) > 0 || len(res.Unjudged) > 0 || len(res.Broken) > 0) {
			return discriminateEvidenceRefusal(res, reported, holes)
		}
		return errors.New("check " + res.CheckId + " is red and not named, so the plan is not the only thing wrong")
	case res.Status != checkStatusFail:
		return errors.New("check " + res.CheckId + " is " + res.Status + ", not a recorded failure")
	case res.NoVerdict != nil && *res.NoVerdict:
		return errors.New("check " + res.CheckId + " recorded no verdict, which is a plumbing defect and not a plan defect")
	}
	return nil
}

// discriminateEvidenceRefusal admits the red discriminate check when it failed, every surviving
// operation is accounted for, and every broken scenario (and every broken scenario an unjudged
// operation names) is a named scenario; otherwise it says why not. A surviving operation whose
// line lists the holes expected to kill it is accounted for when a report names one of those holes
// (the fix is to an assertion on it); one whose line lists none, when a named scenario stimulates it.
func discriminateEvidenceRefusal(res CheckResult, named, holes map[string]bool) error {
	if res.Status != checkStatusFail {
		return errors.New("check " + res.CheckId + " is " + res.Status + ", not a recorded failure")
	}
	scenarioIDs := func(contract string, scenarios []string) []string {
		ids := make([]string, 0, len(scenarios))
		for _, s := range scenarios {
			ids = append(ids, CheckKindScenario+":"+contract+":"+s)
		}
		return ids
	}
	isNamed := func(id string) bool { return named[id] }
	for _, s := range res.Survivors {
		if len(s.Holes) > 0 {
			if !slices.ContainsFunc(s.Holes, func(h string) bool { return holes[s.Contract+":"+h] }) {
				return errors.New("check " + res.CheckId + " is red with survivor " + s.Contract + "." + s.Operation + " whose killing holes (" + strings.Join(s.Holes, ", ") + ") are none of them named, so the plan is not the only thing wrong")
			}
			continue
		}
		if ids := scenarioIDs(s.Contract, s.Scenarios); !slices.ContainsFunc(ids, isNamed) {
			return errors.New("check " + res.CheckId + " is red with survivor " + s.Contract + "." + s.Operation + " (stimulated by " + strings.Join(ids, ", ") + ") which no named scenario stimulates, so the plan is not the only thing wrong")
		}
	}
	for _, b := range res.Broken {
		if id := CheckKindScenario + ":" + b.Contract + ":" + b.Scenario; !named[id] {
			return errors.New("check " + res.CheckId + " is red with broken scenario " + id + " which is not named, so the plan is not the only thing wrong")
		}
	}
	// testgen prints an unjudged operation only when every scenario stimulating it is TP-BROKEN, so
	// the loop above has already required each of them named; this one holds the record to that
	// (an unjudged op with no broken scenario, or one the Broken list lacks, is refused too).
	for _, u := range res.Unjudged {
		if ids := scenarioIDs(u.Contract, u.Broken); len(ids) == 0 || slices.ContainsFunc(ids, func(id string) bool { return !named[id] }) {
			return errors.New("check " + res.CheckId + " is red with unjudged " + u.Contract + "." + u.Operation + " (broken: " + strings.Join(ids, ", ") + ") which is not named, so the plan is not the only thing wrong")
		}
	}
	return nil
}

// planDefectUpheld refuses a hole an earlier report named whose answer has not changed since: the
// plan's review already ruled on it. The refusal is typed (PlanDefectRepeated), so the delivery
// Manager can tell this repeat from every other refusal and escalate it (RUN-053).
func planDefectUpheld(reports, prior []PlanDefectReport, current map[string]string) error {
	for _, r := range reports {
		for _, h := range r.Holes {
			key := r.Contract + ":" + h
			for _, p := range prior {
				if p.Contract == r.Contract && slices.Contains(p.Holes, h) && p.Baseline[key] == current[key] {
					return &PlanDefectRepeated{Contract: r.Contract, Hole: h}
				}
			}
		}
	}
	return nil
}

// PlanDefectRepeated is AdmitPlanDefects' refusal of a report naming a hole an earlier report named
// and the plan's review upheld, unchanged since: the plan's author has already answered it the only
// way its form allows.
type PlanDefectRepeated struct {
	Contract string
	Hole     string
}

func (e *PlanDefectRepeated) Error() string {
	return "the answer to hole " + e.Hole + " was reported before and upheld; integration must fix the component"
}

// StampUpstreamRuleRefs resolves each reference against errs, the Error findings the draft's
// refusal reported, and returns them with Finding set to the refusal's message. A rule outside
// CoreUseCaseRules, or one errs does not carry at that use case (and scenario, when given), is
// refused: an agent names only what the refusal reported.
func StampUpstreamRuleRefs(p *Project, refs []UpstreamRuleRef, errs []methodcheck.Finding) ([]UpstreamRuleRef, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	cuc, err := committedCoreUseCases(p)
	if err != nil {
		return nil, err
	}
	out := make([]UpstreamRuleRef, 0, len(refs))
	for _, ref := range refs {
		if !methodcheck.IsCoreUseCaseRule(methodcheck.RuleID(ref.RuleID)) {
			return nil, fmt.Errorf("%q is not a core-use-case rule (%s)", ref.RuleID, coreUseCaseRuleList())
		}
		uc, err := resolveUpstreamUseCase(cuc, ref.UseCase)
		if err != nil {
			return nil, err
		}
		ref.Scenario = strings.TrimSpace(ref.Scenario)
		i := slices.IndexFunc(errs, func(f methodcheck.Finding) bool {
			return f.Severity == methodcheck.SeverityError && string(f.RuleID) == ref.RuleID && f.Location != nil &&
				f.Location.UseCase == string(uc.ID) && (ref.Scenario == "" || f.Location.Scenario == ref.Scenario)
		})
		if i < 0 {
			return nil, fmt.Errorf("%s reports no Error at %s%s: name only what the refusal reported", ref.RuleID, uc.ID, scenarioSuffix(ref.Scenario))
		}
		out = append(out, UpstreamRuleRef{RuleID: ref.RuleID, UseCase: string(uc.ID), Scenario: ref.Scenario, Finding: errs[i].Message})
	}
	return out, nil
}

func scenarioSuffix(scenario string) string {
	if scenario == "" {
		return ""
	}
	return " scenario " + scenario
}

func coreUseCaseRuleList() string {
	ids := methodcheck.CoreUseCaseRules()
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = string(id)
	}
	return "core-use-case rules: " + strings.Join(names, ", ")
}

// committedCoreUseCases is the committed core-use-case model of p, or why there is none.
func committedCoreUseCases(p *Project) (*CoreUseCases, error) {
	if p.CoreUseCases.Status != ReviewCommitted {
		return nil, fmt.Errorf("the core use cases are not committed, so there is nothing upstream to report against")
	}
	cuc, ok := p.CoreUseCases.Model.(*CoreUseCases)
	if !ok || cuc == nil {
		return nil, fmt.Errorf("the committed core use cases carry no model")
	}
	return cuc, nil
}

// resolveUpstreamUseCase finds one committed use case by id, or by name folded for case.
func resolveUpstreamUseCase(cuc *CoreUseCases, ref string) (UseCase, error) {
	want := strings.TrimSpace(ref)
	for _, d := range cuc.Decisions {
		if string(d.UseCase.ID) == want || strings.EqualFold(d.UseCase.Name, want) {
			return d.UseCase, nil
		}
	}
	return UseCase{}, fmt.Errorf("no committed use case is named or identified %q", ref)
}

// upstreamGateKind is the artifact kind the route's gate judges.
func upstreamGateKind(route methodassets.UpstreamRoute) (ArtifactKind, error) {
	lc, ok := methodassets.LifecycleFor(route.ActivityType)
	if !ok {
		return 0, fmt.Errorf("the method assets carry no lifecycle %q", route.ActivityType)
	}
	for _, g := range lc.Tasks {
		if g.ID != route.Gate || g.Reviews == "" {
			continue
		}
		for _, d := range lc.Tasks {
			if d.ID != g.Reviews {
				continue
			}
			name := d.ArtifactKind
			if name != "" {
				name = strings.ToLower(name[:1]) + name[1:]
			}
			if k, ok := ArtifactKindFromWireName(name); ok {
				return k, nil
			}
		}
	}
	return 0, fmt.Errorf("gate %s.%s judges no artifact slot", route.ActivityType, route.Gate)
}

// resolveUpstreamNode finds one reference among the committed use cases (by id, or by name
// folded for case) and holds its node to the kinds a call chain must realize.
func resolveUpstreamNode(cuc *CoreUseCases, ref UpstreamNodeRef) (UpstreamNode, error) {
	want := strings.TrimSpace(ref.UseCase)
	for _, d := range cuc.Decisions {
		uc := d.UseCase
		if string(uc.ID) != want && !strings.EqualFold(uc.Name, want) {
			continue
		}
		if uc.Activity == nil {
			return UpstreamNode{}, fmt.Errorf("use case %q has no activity diagram", uc.Name)
		}
		for _, n := range uc.Activity.Nodes {
			if n.ID != strings.TrimSpace(ref.Node) {
				continue
			}
			kind := activityNodeKindNames[n.Kind]
			if !upstreamMustRealize(n.Kind) {
				return UpstreamNode{}, fmt.Errorf("node %s of %q is a %s, which carries no realization obligation, so it cannot block a chain", n.ID, uc.Name, kind)
			}
			return UpstreamNode{UseCaseID: string(uc.ID), UseCaseName: uc.Name, NodeID: n.ID, Kind: kind, Label: n.Label}, nil
		}
		return UpstreamNode{}, fmt.Errorf("use case %q has no node %q", uc.Name, ref.Node)
	}
	return UpstreamNode{}, fmt.Errorf("no committed use case is named or identified %q", ref.UseCase)
}

// StalePlans is, of the named recorded plans (nil: every recorded plan, the acceptance plan under
// testplan.AcceptanceKey among them), those that fill an older form than the document derives now
// (StaleForms), sorted.
func StalePlans(ctx context.Context, p *Project, keys []string) ([]string, error) {
	stale, err := StaleForms(ctx, p, keys)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(stale)), nil
}

// StaleForms is, of the named recorded plans (nil: every recorded plan, the acceptance plan under
// testplan.AcceptanceKey among them), each that fills an older form than the document derives now, to
// the Digest of the form it owes ("" when its form no longer derives): the recorded formDigest is not
// the current form's. It is THE stale-plan computation: the state tool's write-gate policy reads it,
// and the delivery walk through its own read (designSessionAccess.ReadStalePlansOnBranch). Every form
// is built over one testplan.Analysis, the derivation the whole-document gate shares.
//
// It FAILS CLOSED: a document that does not encode or decode for the forms is an error, never "no
// plan is stale", so a caller cannot read a broken document as current; so is a project read through
// the envelope, which carries no plans to judge; and so is a cancelled ctx, checked between forms.
//
// A plan's verdict is memoized by the content of the document it was judged in (staleFormsMemo): a
// form costs the whole derivation, about 9 s for the own project's 33 plans, and the walk asks again
// of a document that has mostly not changed. A document that differs in any byte of its canonical
// encoding is judged afresh.
func StaleForms(ctx context.Context, p *Project, keys []string) (map[string]string, error) {
	named := func(k string) bool { return keys == nil || slices.Contains(keys, k) }
	if p.ReadThroughEnvelope {
		return nil, fmt.Errorf("stale plans: the project was read through the envelope, which carries no plans; read them with designSessionAccess.ReadStalePlansOnBranch")
	}
	if p.PhaseArtifacts == nil {
		return map[string]string{}, nil
	}
	recorded := recordedFormDigests(p.PhaseArtifacts)
	want := slices.DeleteFunc(slices.Collect(maps.Keys(recorded)), func(k string) bool { return !named(k) })
	if len(want) == 0 {
		return map[string]string{}, nil
	}
	raw, err := EncodeProjectJSON(*p)
	if err != nil {
		return nil, fmt.Errorf("stale plans: encode the document: %w", err)
	}
	doc := sha256.Sum256(raw)
	verdicts := map[string]staleForm{}
	var judge []string
	for _, k := range want {
		if v, ok := staleFormsMemo.get(doc, k); ok {
			verdicts[k] = v
		} else {
			judge = append(judge, k)
		}
	}
	if len(judge) > 0 {
		judged, err := judgeStaleForms(ctx, raw, recorded, judge)
		if err != nil {
			return nil, err
		}
		for k, v := range judged {
			staleFormsMemo.put(doc, k, v)
			verdicts[k] = v
		}
	}
	out := map[string]string{}
	for k, v := range verdicts {
		if v.stale {
			out[k] = v.owed
		}
	}
	return out, nil
}

// judgeStaleForms is StaleForms's verdict on each plan of keys in the encoded document raw, whose
// recorded formDigests are recorded: every form built over one testplan.Analysis.
func judgeStaleForms(ctx context.Context, raw []byte, recorded map[string]string, keys []string) (map[string]staleForm, error) {
	mp, ok, err := methodcheck.DecodeProject(raw)
	if err != nil {
		return nil, fmt.Errorf("stale plans: decode the document for its forms: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("stale plans: the document records plans but decodes as no project")
	}
	a := testplan.NewAnalysis(mp)
	out := map[string]staleForm{}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("stale plans: %w", err)
		}
		var v staleForm
		staleFormsDerived.Add(1)
		form, err := a.Form(k)
		if err != nil {
			v = staleForm{stale: true}
		} else if form.Digest != recorded[k] {
			v = staleForm{stale: true, owed: form.Digest}
		}
		out[k] = v
	}
	return out, nil
}

// staleFormsDerived counts the forms StaleForms has derived (StaleFormsDerivations).
var staleFormsDerived atomic.Int64

// StaleFormsDerivations is how many plan forms StaleForms has derived in this process: a verdict the
// memo answers derives none. The memo's test reads it.
func StaleFormsDerivations() int64 { return staleFormsDerived.Load() }

// staleForm is one plan's StaleForms verdict: whether it is stale, and the digest of the form it owes
// ("" when its form no longer derives).
type staleForm struct {
	stale bool
	owed  string
}

// staleFormsMemoDocs is how many documents' verdicts staleFormsMemo keeps: the walk reads main and an
// activity branch or two at a time, so a handful covers the documents a worker judges in turn.
const staleFormsMemoDocs = 8

// staleFormsMemo is StaleForms's memo: by the sha256 of a document's canonical encoding, each plan's
// verdict in it. It keeps the staleFormsMemoDocs documents judged last, dropping the oldest.
var staleFormsMemo = &staleFormsCache{byDoc: map[[sha256.Size]byte]map[string]staleForm{}}

type staleFormsCache struct {
	mu    sync.Mutex
	byDoc map[[sha256.Size]byte]map[string]staleForm
	order [][sha256.Size]byte // oldest first
}

func (c *staleFormsCache) get(doc [sha256.Size]byte, key string) (staleForm, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.byDoc[doc][key]
	return v, ok
}

func (c *staleFormsCache) put(doc [sha256.Size]byte, key string, v staleForm) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.byDoc[doc]
	if !ok {
		if len(c.order) == staleFormsMemoDocs {
			delete(c.byDoc, c.order[0])
			c.order = c.order[1:]
		}
		m = map[string]staleForm{}
		c.byDoc[doc] = m
		c.order = append(c.order, doc)
	}
	m[key] = v
}

// recordedFormDigests is the formDigest of every recorded plan, the acceptance plan's under
// testplan.AcceptanceKey.
func recordedFormDigests(pa *PhaseArtifacts) map[string]string {
	out := map[string]string{}
	for k, rec := range pa.TestPlan {
		out[k] = rec.FormDigest
	}
	if pa.AcceptancePlan != nil {
		out[testplan.AcceptanceKey] = pa.AcceptancePlan.FormDigest
	}
	return out
}

// PlanHoleDigests digests every answer of the named contracts' plans, keyed "<contract>:<hole>": each
// hole's fill, each principal (principal/<actor>) and the extra subjects (subjects). Equal digests
// mean the answer did not change.
func PlanHoleDigests(p *Project, contracts []string) (map[string]string, error) {
	out := map[string]string{}
	if p.PhaseArtifacts == nil {
		// Read through the envelope, which carries the digests and not the plans.
		for key, digest := range p.PlanDigests {
			contract, _, _ := strings.Cut(key, ":")
			if slices.Contains(contracts, contract) {
				out[key] = digest
			}
		}
		return out, nil
	}
	for _, contract := range contracts {
		rec, ok := p.PhaseArtifacts.TestPlan[contract]
		if !ok {
			continue
		}
		answers, err := planAnswers(rec)
		if err != nil {
			return nil, fmt.Errorf("digest the %s plan: %w", contract, err)
		}
		for hole, answer := range answers {
			digest, err := answerDigest(answer)
			if err != nil {
				return nil, fmt.Errorf("digest hole %s of the %s plan: %w", hole, contract, err)
			}
			out[contract+":"+hole] = digest
		}
	}
	return out, nil
}

// planAnswers is every answer of a plan by the hole it answers: each hole's fill (its envelope), each
// principal under principal/<actor>, and the extra subjects under subjects when there are any.
func planAnswers(rec TestPlanRecord) (map[string]any, error) {
	answers := map[string]any{}
	for hole, f := range rec.Holes {
		raw, err := marshalFill(f)
		if err != nil {
			return nil, fmt.Errorf("hole %s: %w", hole, err)
		}
		answers[hole] = raw
	}
	for actor, pr := range rec.Principals {
		answers[string(testplan.PrincipalHole(actor))] = pr
	}
	if len(rec.Subjects) > 0 {
		answers[string(testplan.SubjectsHole)] = rec.Subjects
	}
	return answers, nil
}

// PlanAnswersHole reports whether hole is answered by the contract's committed plan: a hole of its
// fill, a principal/<actor> of its principals, or subjects when it has extra subjects.
func PlanAnswersHole(p *Project, contract, hole string) bool {
	if p.PhaseArtifacts == nil {
		return false
	}
	rec, ok := p.PhaseArtifacts.TestPlan[contract]
	if !ok {
		return false
	}
	if _, ok := rec.Holes[hole]; ok {
		return true
	}
	if actor, ok := strings.CutPrefix(hole, "principal/"); ok {
		_, has := rec.Principals[actor]
		return has
	}
	return hole == string(testplan.SubjectsHole) && len(rec.Subjects) > 0
}

// answerDigest digests one answer's content. Absent, null and empty read alike: an answer read back
// through a workflow's data converter may spell an empty list differently from the one the state tool
// read off the branch, and that is not a change to the answer.
func answerDigest(answer any) (string, error) {
	raw, err := json.Marshal(answer)
	if err != nil {
		return "", err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	raw, err = json.Marshal(dropEmptyValues(v))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// dropEmptyValues removes the null, empty-list and empty-object members of a decoded document.
func dropEmptyValues(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			e = dropEmptyValues(e)
			switch c := e.(type) {
			case nil:
				continue
			case []any:
				if len(c) == 0 {
					continue
				}
			case map[string]any:
				if len(c) == 0 {
					continue
				}
			}
			out[k] = e
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = dropEmptyValues(e)
		}
		return out
	}
	return v
}

// OperatingModel declares WHO OPERATES the built application — a PROJECT-LEVEL
// choice made at creation (founder ruling 2026-07-05, from live QA: the gtdapp
// deployment artifact drafted an arbitrary AWS EKS/RDS/CloudFront topology, which
// is only legitimate when the customer runs the app themselves).
//
// It is a Method INPUT, deliberately distinguished from the review-gated artifacts:
// it is NOT an ArtifactModel, is NOT held in an ArtifactSlot, and carries NO
// AwaitingReview/Committed lifecycle — a plain, settable field on Project (the same
// posture as ResearchInput / OperatorPaused), set once at creation and read by the
// OperationalConcepts (deployment topology) and PlanningAssumptions (launch
// infrastructure) draft prompts to CONSTRAIN what infrastructure the design may draw.
//
// String-encoded (not an ordinal enum) so the on-disk JSON is self-describing and a
// pre-field project.json decodes cleanly to the DEFAULT (selfOperated) — see
// OrDefault + the decodeProjectDoc default.
type OperatingModel string

const (
	// OperatingModelSelfOperated — the customer runs the built app in their OWN
	// infrastructure (today's behavior; any cloud/infra the design justifies). This
	// is the DEFAULT and the back-compat value for every project that pre-dates the
	// field.
	OperatingModelSelfOperated OperatingModel = "selfOperated"

	// OperatingModelArchistratorOperated — archistrator OPERATES the app on the
	// platform. The design is then CONSTRAINED to the archistrator-platform palette
	// ONLY: CloudNativePG Postgres (framework-go-infrastructure-postgres), Temporal
	// (framework-go-infrastructure-temporal), Keycloak auth
	// (framework-go-infrastructure-keycloak), the otel stack
	// (framework-go-infrastructure-otel), deployed to the platform Kubernetes cluster
	// via the ArgoCD stack at software/k8s. NO AWS RDS/EKS/CloudFront/bespoke cloud —
	// those are self-operated-only.
	OperatingModelArchistratorOperated OperatingModel = "archistratorOperated"
)

// DefaultOperatingModel is the back-compat default applied on read to any project.json
// that pre-dates the field (an empty value). Self-operated preserves today's open
// deployment guidance for every existing project.
const DefaultOperatingModel = OperatingModelSelfOperated

// IsZero reports whether the model is unset (an empty value — a pre-field project).
func (m OperatingModel) IsZero() bool { return m == "" }

// OrDefault returns the model, substituting the DEFAULT (selfOperated) for an empty
// value. Applied on decode so every in-memory Project carries a concrete model and
// every reader (prompts, wire) sees selfOperated for pre-field projects.
func (m OperatingModel) OrDefault() OperatingModel {
	if m == "" {
		return DefaultOperatingModel
	}
	return m
}

// Valid reports whether the model is one of the two known values. Used by the
// SetOperatingModel write pre-condition to reject an unknown wire value.
func (m OperatingModel) Valid() bool {
	switch m {
	case OperatingModelSelfOperated, OperatingModelArchistratorOperated:
		return true
	default:
		return false
	}
}

// ProjectSummary is the catalog row for the landing grid (Task 2.3). It is a
// derived projection of the head-state — NOT a stored shape — returned by
// ListProjects: identity + display fields plus the current-phase progress
// (committed vs total artifact slots) so the grid can render a progress badge
// without loading every project's full slot set.

// committed artifact slots in the current phase
// total required artifact slots in the current phase

// Phase identifies the lifecycle phase the project currently sits in.
// Additive as later Managers come online. (projectStateAccess.md §3.1)

// PhaseSystemDesign is Phase 1 — driven by systemDesignManager.

// PhaseProjectDesign is Phase 2 — reachable once Phase 1 is sealed (advancePhase).

// PhaseConstruction is Phase 3 — reachable once Phase 2 is sealed by
// projectDesignManager.advanceToConstruction (which seals the SDP-review option
// gate). The Phase-3 work itself is owned by the constructionManager; this
// constant only gives AdvancePhase a clean target beyond PhaseProjectDesign so
// the Phase-2 seal increments into a named phase rather than an unnamed ordinal.
// (projectDesignManager.md §2.4 / PHASE NOTE — additive.)

// additive as later phases come online (Operations)

// ArtifactReviewStatus is the per-slot review state in the Project head-state
// aggregate. (projectStateAccess.md §3.1)

// ReviewNone — the slot has never been staged (zero value).

// ReviewAwaitingReview — staged, suspended at the review gate.

// ReviewCommitted — architect approved.

// ReviewRejected — architect rejected (will redraft); model retained for the redraft baseline.

// ReviewWithdrawn — architect abandoned at the gate.

// ArtifactModel is the closed interface every typed Method model implements.
// Kind() lets stageArtifactForReview route a model to its named slot by concrete
// Go type; isArtifactModel() is unexported and seals the sum — only the models
// enumerated in this package (System, and the models in Task 3) satisfy it.
//
// This is NOT an open extension point — extending it would resurrect the retired
// ArtifactSchema volatility. The Method is a stable book; the artifact set is closed.
// (projectStateAccess.md §3.1)
type ArtifactModel interface {
	Kind() ArtifactKind
	isArtifactModel() // unexported: closes the sum to this package's models
}

// ArtifactSlot pairs a review status with the typed model and the architect's
// notes for a single named artifact slot in the Project aggregate.
// (projectStateAccess.md §3.1)
//
// CRITIQUE READ-BACK CARRIER (additive, D-MSD-Δ amendment ratified 2026-06-15).
// CritiqueVerdict + CritiqueNotes are a FIRST-CLASS, optional, defaulted-empty
// read-back location for the PM-critique round-trip the systemDesignManager runs
// before the human gate. They are DISTINCT from Notes (whose frozen meaning —
// architect reject/withdraw rationale — is 100% preserved): the senior review of
// C-MSD-Δ found that overloading Notes as the critique carrier produces a concrete
// misread on the PM-kind reject loop (a RejectArtifact writes slot.Notes, then a
// critique read-back with no intervening Stage would misclassify the architect's
// reject notes as the PM verdict) and that "empty Notes = approve" is ambiguous.
// These dedicated fields remove that overload.
//
//   - SINGLE WRITER: the PM-critique agentic Action, via the committed
//     .aiarch/state/project.json (the slot's critiqueVerdict / critiqueNotes JSON
//     keys). aiarch's server-side thin-write verbs NEVER set them — and
//     StageArtifactForReview / the status-transition verbs CLEAR them (so a stale
//     critique from a prior round can never leak across a redraft/reject loop).
//   - SINGLE READER: the systemDesignManager's readBackCritique (after a critique
//     dispatch reaches PhaseSucceeded). CritiqueVerdict drives the verdict; the
//     "empty Notes = approve" ambiguity is gone — see readBackCritique for the
//     missing-verdict safe-default rule (a critique-expected read-back with an
//     empty verdict is a draft failure, NOT a silent approve).
//
// Defaulted-empty (omitempty in the slot codec) so every existing reader/writer —
// and the out-of-process aiarch-validate CLI decode — is unaffected.

// the canonical typed model; nil only while ReviewNone
// architect rationale; populated by the ResourceAccess layer on Reject/Withdraw

// CritiqueVerdict is the PM-critique read-back verdict for this slot
// ("" | CritiqueVerdictApprove | CritiqueVerdictRevise). Empty == no critique
// committed for the current draft. Written ONLY by the PM-critique Action;
// cleared by StageArtifactForReview / the status-transition verbs.

// CritiqueNotes is the PM-critique read-back revision guidance, carried on a
// Revise verdict. Distinct from Notes (the architect's reject/withdraw rationale).

// Canonical CritiqueVerdict carrier values written into ArtifactSlot.CritiqueVerdict
// by the PM-critique Action and read back by the systemDesignManager. They are the
// projectStateAccess-layer string encoding of the Manager's CritiqueVerdict enum;
// the Manager maps between the two so the typed enum stays the Manager's own surface.
const (
	// CritiqueVerdictApprove ratifies the just-committed draft unchanged.
	CritiqueVerdictApprove = "approve"
	// CritiqueVerdictRevise asks for a redraft; CritiqueNotes carries the guidance.
	CritiqueVerdictRevise = "revise"
)

// MaxReviewNoteRunes is the most runes one review note may carry on BOTH ends of the
// review contract (a critic's revise notes via setCritiqueVerdict, and an operator's
// send-back/override note at the delivery façade), so every critic note can be relayed
// whole through the human gate's send-back door and project.json never carries
// unbounded review prose.
const MaxReviewNoteRunes = 4000

// Project is the head-state aggregate — the "sane state object" the contract is
// built around. Read whole; never folded. Each Phase-1/2 artifact is a NAMED
// TYPED SLOT, not a map[ArtifactKind]ArtifactRef. Named slots over a map: the
// set of Method artifacts is closed and known (the book defines exactly these),
// so a struct of named fields is the faithful, self-documenting encoding and
// prevents an unknown ArtifactKind ever appearing.
//
// The ArtifactKind enum is retained for the generic write verbs and internal
// slot-by-kind lookup used by the RA implementation. (projectStateAccess.md §3.2)
type Project struct {
	ID      ProjectID
	Version Version
	Phase   Phase

	// Owner is the principal that owns this project — the catalog scope used by
	// ListProjects. Set once at CreateProject; the project is born explicitly with
	// an owner rather than implicitly on first write. (Task 2.3)
	Owner OwnerScope
	// Name is the human-readable project name shown in the landing grid. Set at
	// CreateProject. (Task 2.3)
	Name string

	// OperatingModel declares WHO OPERATES the built app — selfOperated (the
	// customer runs it in their own infra; the DEFAULT + back-compat value) or
	// archistratorOperated (archistrator operates it on the platform, which
	// CONSTRAINS the deployment design to the platform palette). A Method INPUT,
	// NOT an ArtifactModel and NOT review-gated (founder ruling 2026-07-05). Set at
	// creation via SetOperatingModel; read by the OperationalConcepts + Planning
	// Assumptions draft prompts to constrain infrastructure. A pre-field project.json
	// decodes to the DEFAULT (selfOperated) — see decodeProjectDoc.
	OperatingModel OperatingModel

	// Research is the Phase-1 research corpus the system-design sequence STARTS from
	// (➕ 2026-05-29; F42 files-not-JSON 2026-07-05). A Method INPUT, NOT an
	// ArtifactModel and NOT review-gated. The corpus CONTENT lives as files at
	// .aiarch/state/research/<slug>.txt in the project repo (F42): SetResearchInput
	// takes the wire {title,content} but persists ONLY the {Title, Path, ContentBytes}
	// POINTER here (content structurally absent from project.json), writing the file +
	// pointer in ONE atomic commit. Zero value (no Sources) == not yet provided.
	Research ResearchCorpus

	// ActivityGit is the per-activity git-forward head-state, keyed by ActivityID
	// (➕ 2026-06-12, D-PA-GIT, projectStateAccess.md §GIT-HEAD-STATE). Additive,
	// populated only in Phase 3 (nil until the first Record* git verb) — the same
	// posture as the §2-DELTA Construction facet and ResearchInput. The durable
	// mirror of what IPullRequestRail returns; PROVIDER-OPAQUE (opaque String()
	// handles + a typed CI enum, no provider lexeme). Read whole via readProject so
	// the webClient (C-CW-GIT) can project each row onto the ux-mock GitRef.
	ActivityGit map[string]ActivityGitStatus

	// ActivityExecution is the per-activity execution record, keyed by ActivityID.
	// Additive, populated only in Phase 3 (nil until the first OpenActivity call) — same
	// posture as ActivityGit. It holds the two append-only ledgers and the head facts;
	// the coarse lifecycle every reader used to find stored here is DERIVED from them
	// (EffectiveConstructionPhase). Renamed from ActivityConstruction in stage-3 task 4.
	ActivityExecution map[string]ActivityExecution

	// ConstructionProgress is the project-level Phase-3 tracking snapshot (ux-mock
	// Tracker framing scalars). Additive, nil until seeded by the bootstrap generator.
	// EV curves are NOT stored here — they are derived at read time from the per-activity
	// status + the network. Only the framing scalars are seeded.
	ConstructionProgress *ConstructionProgress

	// ServiceContracts is the per-component typed service-contract corpus (extracted
	// from the real contract markdown). Additive, keyed by component name, nil until seeded.
	ServiceContracts map[string]ServiceContract

	// PhaseArtifacts holds the typed phase-scoped artifacts produced during Phase-3
	// construction (SRS, test plans, integration notes, UI designs, etc.). Additive,
	// nil until the first RecordPhaseArtifactProduced call.
	PhaseArtifacts *PhaseArtifacts `json:"phaseArtifacts,omitempty"`

	// TestingState holds the project-level testing artifacts produced by N-* activities
	// (system test plan, harness, perf rig, quality gates, test runs, defects). Additive,
	// nil until the first testing activity produces output.
	// PlanDigests is the digests a project read through the envelope carries in place of its
	// plans (PlanHoleDigests); nil on a project read off the document, which has the plans.
	PlanDigests map[string]string `json:"-"`
	// ReadThroughEnvelope marks a project ProjectEnvelope.Decode built: it carries no plans, so no
	// computation over them (StaleForms) may read it as a document. Never encoded.
	ReadThroughEnvelope bool          `json:"-"`
	TestingState        *TestingState `json:"testingState,omitempty"`

	// UpstreamDefects are design drafts' reports that an upstream artifact's nodes have no
	// call to make (UpstreamDefectReport). They live on the reporting activity's branch,
	// where the Manager reads them; each carries an id, so siblings merge as a set.
	UpstreamDefects []UpstreamDefectReport `json:"upstreamDefects,omitempty"`

	// OperatorPaused is set when an operator pauses the project's construction
	// (RecordOperatorPaused) and cleared when the operator resumes it
	// (RecordOperatorResumed, plan B1.7). Every construction pump honours it; the field
	// is additive and defaults false.
	OperatorPaused bool
	// PauseReason is the operator-supplied reason for the pause. Empty when not paused.
	PauseReason string

	// ReviewPolicy is the per-project committed configuration of which (activity-type,
	// phase) pairs require human approval during construction. The zero value gates
	// nothing — the construction loop behaves as before this feature was introduced.
	ReviewPolicy ReviewPolicy `json:"reviewPolicy"`
	// RuleWaivers are the project's conscious, dated exceptions to named methodcheck rules
	// (ruling 8): a waived rule's Errors are Warnings until its waiver expires. Empty for a
	// project that waives nothing, which is every new project.
	RuleWaivers []RuleWaiver `json:"ruleWaivers,omitempty"`
	// ModuleDir is the repo-relative directory holding the project's Go module
	// (server/go.mod). Empty means the repo root, the scaffold default.
	ModuleDir string `json:"moduleDir,omitempty"`
	// WorkspaceRepos are the sibling repos besides this project's own that a service
	// contract's ownedPaths may name ("@<id>/<dir>"). The project's one repo stays where the
	// construction worktree, merge and state live; a workspace repo is a second checkout the
	// task edits on the same activity branch. Each id is a plain name unique in the list, each
	// relPath a relative path from the project's repo to the sibling checkout. Omitted when empty.
	WorkspaceRepos []WorkspaceRepo `json:"workspaceRepos,omitempty"`
	// Regenerate are the project's own repo's module regenerations (ruling C): commands a
	// pin bump or a repo's own module regeneration needs (a `go mod tidy`, a
	// `go run ./cmd/gen-scaffold-mod`), declared here per module, never hardcoded. Each Dir is
	// relative to the project's repo. Construction agents are offline, so the job's gate runs
	// them OUTSIDE the sandbox and commits their output. Omitted when empty.
	Regenerate []ModuleRegeneration `json:"regenerate,omitempty"`

	// UpdatedAt is the document's updatedAt as committed: the server-resolved time of
	// the last state mutation. The git store stamps a fresh one on every write; a
	// decode → encode with no fresh stamp (the construct-mode tools, the migrations)
	// carries it through unchanged, so the round trip loses nothing.
	UpdatedAt time.Time

	// ---- Phase 1 slots ----
	Mission              ArtifactSlot // Model is *MissionStatement when populated
	Glossary             ArtifactSlot // Model is *Glossary
	ScrubbedRequirements ArtifactSlot // Model is *ScrubbedRequirements (OQ-2)
	Volatilities         ArtifactSlot // Model is *Volatilities
	CoreUseCases         ArtifactSlot // Model is *CoreUseCases
	SystemDesign         ArtifactSlot // Model is *System (Grammar A)
	OperationalConcepts  ArtifactSlot // Model is *DeploymentOperationsModel
	StandardCheck        ArtifactSlot // Model is *StandardCheck

	// ---- Phase 2 slots (additive; design-only until projectDesignManager is built) ----
	PlanningAssumptions  ArtifactSlot // Model is *PlanningAssumptions
	ActivityList         ArtifactSlot // Model is *ActivityList
	Network              ArtifactSlot // Model is *Network
	NormalSolution       ArtifactSlot // Model is *Solution
	SubcriticalSolution  ArtifactSlot // Model is *Solution
	CompressedSolution   ArtifactSlot // Model is *Solution
	DecompressedSolution ArtifactSlot // Model is *Solution
	RiskModel            ArtifactSlot // Model is *RiskModel
	SdpReview            ArtifactSlot // Model is *SdpReview
}

// Phase-2 estimation INPUT value types (projectStateAccess.md §3.6; projectDesignManager.md §3).
//
// ProjectOption is the value snapshot the projectDesignManager ASSEMBLES from the
// committed Phase-2 head-state slots (PlanningAssumptions + ActivityList + Network +
// the per-option Solution) and feeds BY VALUE to the three estimate Engines
// (estimationEngine, operationEstimationEngine, settlementEngine). It is NOT an
// ArtifactModel and is NOT a stored slot — it never appears in the Project
// aggregate. The Engines read it; they never re-fetch it (Engines do no I/O).
//
// These value types are CANONICAL HERE (the Phase-2 project models owned by
// projectStateAccess) so the downward Engine import (engine → projectstate, the
// same edge artifactValidationEngine already uses) carries them without an upward
// dependency. The Engine OUTPUT value objects (ConstructionEstimate / OperationForecast
// / Projection) live in their owning Engine packages.

// Money is an exact integer-minor-units amount plus an ISO-4217 currency. NEVER a
// float (settlementEngine.md §3). Signed: a positive net is a payout, a negative
// net is a shortfall charge. (A package-local money type for the Phase-2 estimation
// path; the cross-component canonical-Money consolidation into framework-go is a
// noted follow-up, out of scope for C-MPD.)

// signed minor units, e.g. 1299 == 12.99
// ISO-4217, e.g. "USD"

// OptionID identifies one assembled ProjectOption within an SDP review.

// InfrastructureKind is the opaque discriminator the operationEstimationEngine
// pivots on (operationEstimationEngine.md §3). The launch infrastructure is
// Go + Temporal + Postgres; future kinds are additive.

// InfrastructureKindGoTemporalPostgres is the launch infrastructure.

// UsageAssumption is the customer's DECLARED expectation of end-user load, fed to
// operationEstimationEngine.estimateForOption for the operation-side forecast
// (operationEstimationEngine.md §3).

// ComputeCostKind is the closed set of compute pass-through pricing regimes
// (settlementEngine.md §3).

// ScheduleKind is the settlement cadence (settlementEngine.md §3).

// SettlementTerms is the customer's settlement-terms snapshot carried BY VALUE on
// the option (settlementEngine.md §3; operationEstimationEngine OQ-2/FU-OE-A — the
// option carries the terms). settlementEngine.projectCommitTimeComputeCost reads
// only this. REVENUE SHARE IS NOT A MEMBER (stage 4b2, founder ruling): the platform
// bills a usage-based hosting fee for operating a delivered system and nothing else,
// so the concept is gone from the vocabulary rather than carried at zero.

// markup on metered compute cost

// OptionActivity is one activity in an option's CPM network — effort in 5-day
// quanta, its worker class, whether it sits on the critical path, and its
// Fibonacci risk bucket. (Named OptionActivity to avoid colliding with the
// activity-diagram ActivityNode in usecase.go.)

// 1,2,3,5,8,13 (Fibonacci) — higher == riskier

// ActivityNetwork is the option's activity graph as the Engine needs it: the flat
// activity set with effort, worker class, critical-path membership and risk bucket.

// WorkerMix is the option's worker-class build-cost rates (per person-day) plus
// the staffing cap that bounds parallelism.

// build cost per person-day, by worker class
// max concurrent staff (parallelism bound)

// ProjectOption is one of the four assembled solution options (normal /
// decompressed-normal / subcritical / compressed). The Manager assembles it from
// the committed Phase-2 slots and feeds it by value to the three Engines.

// one of the four KindXxxSolution

// ResearchCorpus is the PERSISTED Phase-1 research corpus on Project (F42 files-not-JSON,
// founder ruling 2026-07-05). Unlike the ResearchInput verb INPUT (which carries the raw
// {Title, Content}), the persisted corpus stores only a POINTER per source — the CONTENT
// lives as a file at .aiarch/state/research/<slug>.txt in the project repo, NOT inside
// project.json. SetResearchInput writes the file + this pointer in ONE atomic commit.
type ResearchCorpus struct {
	Sources []ResearchSourceRef `json:"sources"`
}

// ResearchSourceRef is one persisted research pointer: the human Title, the repo-relative
// Path of the corpus file (e.g. ".aiarch/state/research/00-founder-brief.txt" — the
// drafting Action reads it straight off the checked-out repo), and ContentBytes (the byte
// size, so the read model can show "N KB loaded" without shipping the corpus). The raw
// content is deliberately ABSENT — it is structurally gone from project.json (F42/F22).
// JSON keys are lowerCamel per the project.json schema-first casing convention (QA
// defect fix 2026-07-16); project.json documents written before the fix carry the
// legacy capitalized keys ("Sources"/"Title"/"Path"/"ContentBytes") and still decode —
// Go's json.Unmarshal matches field names case-insensitively (regression-tested in
// access_test.go Test_ResearchCorpus_LegacyCapitalizedKeysStillDecode).
type ResearchSourceRef struct {
	Title        string `json:"title"`
	Path         string `json:"path"`
	ContentBytes int64  `json:"contentBytes"`
}

// IsZero reports whether the persisted corpus is unprovided (no sources).
func (r ResearchCorpus) IsZero() bool { return len(r.Sources) == 0 }

// researchDir is the corpus-file directory, RELATIVE to statePathPrefix (.aiarch/state).
// Files ride the projectstate substrate — one atomic CommitSubtree, the same idempotency
// ledger — so no CommitManagedFiles allowlist applies (F42).
const researchDir = "research"

// researchFileRel returns the corpus file key RELATIVE to statePathPrefix for source
// index i with the given title: "research/<NN>-<slug>.txt". The zero-padded index makes
// it deterministic + collision-free even when two sources share a title/slug.
func researchFileRel(i int, title string) string {
	return fmt.Sprintf("%s/%02d-%s.txt", researchDir, i, researchSlug(title))
}

// researchPath returns the REPO-RELATIVE path stored in a ResearchSourceRef (prefixed with
// statePathPrefix), so the drafting Action can open it directly from the repo root.
func researchPath(i int, title string) string {
	return statePathPrefix + "/" + researchFileRel(i, title)
}

// researchSlug lowercases a title and collapses every run of non-alphanumeric characters to
// a single "-", trimming leading/trailing dashes. An empty/symbol-only title yields "source".
func researchSlug(title string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "source"
	}
	return s
}

// ResearchInput is the Phase-1 research corpus the system-design sequence STARTS
// from — the founder brief, competitor analysis, and customer interviews that
// conceptually populate designs/<product>/research/ (projectStateAccess.md §3.8,
// rework-2026-05-29 §2.6).
//
// It is a Method INPUT, deliberately distinguished from the seven co-authored,
// review-gated Method artifacts:
//   - It does NOT implement ArtifactModel (no Kind(), no isArtifactModel()) — it
//     is not part of the closed artifact sum.
//   - It is NOT held in an ArtifactSlot and carries NO ArtifactReviewStatus —
//     there is no AwaitingReview/Committed/Rejected/Withdrawn lifecycle. The
//     architect does not draft it, the PM does not ratify it, the human does not
//     commit it.
//   - It is a plain field on Project (§3.2), set via setResearchInput, read whole
//     via readProject.
//
// The shape is intentionally minimal and design-level — its exact internal layout
// is construction-refinable. The frozen surface is the field + the verb +
// read-whole; not the precise field set.

// Sources is the set of named research documents/sources feeding Phase-1.
// Zero value (no Sources) == not yet provided.

// ResearchSource is one named research document/source feeding Phase-1 system
// design. Title is human-meaningful; Content is the corpus text the mission-draft
// prompt consumes (or a reference resolvable at construction time — refinable).

// IsZero reports whether the ResearchInput is unprovided (no Sources). The
// setResearchInput pre-condition rejects a zero value (projectStateAccess.md §2).
func (r ResearchInput) IsZero() bool { return len(r.Sources) == 0 }

// toolpalette.go — the INTERNAL MCP tool surface for archistrator's own
// ResourceAccess and Engine contracts.
//
// DOCTRINE (agentic-managers spec item 3 + rule 3). Every ResourceAccess/Engine
// contract operation is TOOL-ELIGIBLE: it has a GENERATED internal MCP tool
// (toolcatalog.gen.go, emitted from .serviceContracts by cmd/internaltoolsgen).
// This surface is INTERNAL — it is NEVER part of the public OAS (appgen clients);
// it is the tool catalog aiarch-state-mcp registers inside a design/construction
// GitHub job. aiarch-state-mcp exposes the non-hidden read-only + Engine tools in
// every per-mode set on top of the composed verbs (AgentHidden ops stay refused).
//
// The composed verbs (putDraftModel, publishDraft, respondToReviewComment,
// setCritiqueVerdict, getCommittedSlot, the research reads, reconcile) sit ON TOP
// of this raw surface: doctrine rule 3 says an invariant compiles into a composed
// verb, and a composed verb may SHADOW/replace the raw generated equivalent where
// the raw op would be unsafe for an agent. Ops that stay server-rail-only even
// though they are generated are marked AgentHidden (see cmd/internaltoolsgen) —
// e.g. every raw projectStateAccess WRITE (CommitArtifact/AdvancePhase/… — merge
// authority stays with the server rail; the composed verbs are the agent surface).
//
// projectstate is the home of this surface because it already OWNS the typed
// contract corpus (ServiceContract) AND the typed System model (dynamic views +
// static edges) the palette resolver reads — the same category as the pure
// derivation helpers (CommandFor, DeriveKind, ClassifyType) it already shares
// downward with the Managers. No client/manager import is introduced.

// InternalTool is one generated internal MCP tool descriptor: the durable,
// platform-neutral surface for a single ResourceAccess/Engine contract operation.
// It is DATA (schemas carried raw so they round-trip byte-for-byte); it binds no
// implementation — a design job registers it from this descriptor, and the
// construction rail (a later priority) attaches the executing handler.
type InternalTool struct {
	// Name is the MCP tool name: the owning component's base with its layer
	// suffix (Access/Engine) stripped, lowerFirst, + the operation name — e.g.
	// projectStateAccess.ReadProject → "projectStateReadProject".
	Name string `json:"name"`
	// Component is the owning contract key in .serviceContracts (e.g.
	// "projectStateAccess") — the target component the tool operates.
	Component string `json:"component"`
	// Layer is the Method layer of the owning component ("ResourceAccess" | "Engine").
	Layer string `json:"layer"`
	// Operation is the contract operation's Go method name (e.g. "ReadProject").
	Operation string `json:"operation"`
	// Params is the operation's business parameter names IN DECLARATION ORDER —
	// the ambient leading call Context (fwra.Context / fweng.Context) is NOT
	// included (it is not a business parameter and never appears in InputSchema).
	// The execution rail (cmd/aiarch-state-mcp) uses this ordered list to bind a
	// tool call's named arguments to the live Go method's positional parameters;
	// the order mirrors the schema-first Go signature the contract was generated
	// from, so args[Params[i]] decodes into method parameter i+1 (i+1 skips the
	// bound receiver's leading Context).
	Params []string `json:"params"`
	// ReadOnly is the MCP readOnlyHint. Every Engine operation is read-only
	// (Engines are pure, side-effect-free computation); a ResourceAccess
	// operation is read-only iff its name carries a read verb (Get/Read/List/
	// Query/Observe/Retrieve/Fetch). Derived by cmd/internaltoolsgen from the
	// Method naming convention — the contract's honest, existing read/write signal.
	ReadOnly bool `json:"readOnly"`
	// AgentHidden marks a generated op intentionally NOT exposed to agents even
	// though it is generated — its authority stays on the server rail, or a
	// composed verb replaces it. A tool palette may not name an AgentHidden op.
	AgentHidden bool `json:"agentHidden"`
	// Description is the human tool description an agentic consumer reads.
	Description string `json:"description"`
	// InputSchema and OutputSchema are the tool's self-contained JSON Schemas
	// ($defs inlined to the transitive closure the operation references), carried
	// raw so the generated file round-trips byte-for-byte.
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
}

// InternalToolCatalog returns the full generated internal tool surface for
// archistrator's ResourceAccess + Engine contracts — every operation, INCLUDING
// AgentHidden ones (documentation + the palette lint need the whole set).
func InternalToolCatalog() []InternalTool { return internalToolCatalog() }

// AgentExposableTools returns the catalog minus every AgentHidden op — the
// operations an agentic sub-workflow may be granted. A tool palette may name only
// a tool in this set.
func AgentExposableTools() []InternalTool {
	all := internalToolCatalog()
	out := make([]InternalTool, 0, len(all))
	for _, t := range all {
		if !t.AgentHidden {
			out = append(out, t)
		}
	}
	return out
}

// InternalToolByName looks up a generated tool by its MCP tool name.
func InternalToolByName(name string) (InternalTool, bool) {
	for _, t := range internalToolCatalog() {
		if t.Name == name {
			return t, true
		}
	}
	return InternalTool{}, false
}

// RequireModelFields closes the ZERO-VALUE HOLE in the strict slot codec (F81).
//
// The closed ordinal enums (Layer, ComponentKind, CallMode, Trigger, Classification,
// ActivityNodeKind, …) carry a custom UnmarshalJSON that rejects an unrecognized wire
// name — but encoding/json NEVER invokes UnmarshalJSON for a field that is ABSENT from
// the JSON. An omitted "layer" therefore decodes to Layer(0)==LayerClient with no error,
// and an omitted "kind" to ComponentKind(0)==CompClient. The live F81 failure was a
// System draft that omitted every component's layer: the strict codec silently defaulted
// all 17 components to layer=client, methodcheck passed VACUOUSLY (an all-client system
// violates no layer-interaction rule), machine validation reported 0 ERR, and only an
// unrelated merge conflict prevented a corrupted architecture from committing.
//
// RequireModelFields walks the RAW slot-model JSON and demands that every REQUIRED
// closed-enum / identity field be PRESENT (and, for enum fields, a recognized wire
// value AND — for a component — consistent with its kind). It returns a typed,
// human-actionable error the drafting agent reads and corrects. It is deliberately a
// RAW-JSON pass (not a post-decode struct check) because presence is only observable
// before the struct decode collapses "absent" and "zero" into the same value.
//
// It is wired into BOTH gates that must agree byte-for-byte:
//   - putDraftModel (the MCP write path, agent-facing) — a bad draft is rejected before
//     it can commit, so the agent self-corrects.
//   - decodeSlotsMap (the server read-back codec) — a committed model that would carry a
//     defaulted enum is rejected on read-back with the same strictness, so the write and
//     read paths never disagree (the F36/F66 read-back-parity invariant).
func RequireModelFields(kind ArtifactKind, raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	switch kind {
	case KindSystem:
		return requireSystemFields(raw)
	case KindCoreUseCases:
		return requireCoreUseCasesFields(raw)
	case KindStandardCheck:
		return requireStandardCheckFields(raw)
	case KindVolatilities:
		return requireVolatilitiesFields(raw)
	case KindMission, KindGlossary, KindScrubbedRequirements, KindOperationalConcepts,
		KindPlanningAssumptions, KindActivityList, KindNetwork, KindNormalSolution,
		KindSubcriticalSolution, KindCompressedSolution, KindDecompressedSolution,
		KindRiskModel, KindSdpReview:
		// Every other artifact's required-enum surface either has no zero-value hole that
		// silently corrupts a Method rule, or is fully guarded by methodcheck; add a case
		// above as new enum-bearing models acquire a hole.
		return nil
	}
	return nil
}

// requireSystemFields enforces the presence + consistency of the System model's
// closed-enum / identity fields: every component's id/name/kind/layer, every
// relationship's from/to/mode, and every dynamic view's useCaseId (and each of its
// steps' activityNodeId + its calls' from/to/mode). The load-bearing check is
// layer==canonicalLayer(kind): it catches the live F81 case (kind present, layer
// omitted→client) as a mismatch. The both-omitted case (kind AND layer absent → both
// client → self-consistent) is caught by the presence checks below and, at the
// whole-system level, by the SYSTEM-LAYER-DEGENERATE rule.
// requireComponentFields enforces one component's identity + closed-enum + encapsulates
// surface (extracted from requireSystemFields to keep each function's cognitive
// complexity within the linter's floor).
func requireComponentFields(cRaw json.RawMessage, i int) error {
	obj, err := rawObject(cRaw)
	if err != nil {
		return fmt.Errorf("component %d is not a JSON object: %w", i+1, err)
	}
	label := componentLabel(obj, i)
	if err := requireNonEmptyString(obj, "id", label); err != nil {
		return err
	}
	if err := requireNonEmptyString(obj, "name", label); err != nil {
		return err
	}
	if err := requirePresent(obj, "kind", label); err != nil {
		return err
	}
	if err := requirePresent(obj, "layer", label); err != nil {
		return err
	}
	var kind ComponentKind
	if err := json.Unmarshal(obj["kind"], &kind); err != nil {
		return fmt.Errorf("%s has an unrecognized kind: %w — use one of client|manager|engine|resourceAccess|resource|utility", label, err)
	}
	var layer Layer
	if err := json.Unmarshal(obj["layer"], &layer); err != nil {
		return fmt.Errorf("%s has an unrecognized layer: %w — use one of client|manager|engine|resourceAccess|resource|utility", label, err)
	}
	if want := canonicalLayer(kind); layer != want {
		return fmt.Errorf("%s declares layer %q but its kind %q requires layer %q — the layer is 100%% derivable from the kind; set them to match (a missing layer field silently defaults to \"client\", which is the F81 corruption this rejects)",
			label, enumName(layerNames, layer), enumName(componentKindNames, kind), enumName(layerNames, want))
	}
	if err := requireComponentSurface(obj, label); err != nil {
		return err
	}
	// SYS-ENCAPSULATES (raw twin). encapsulates is a plain string whose zero value is "" —
	// an omitted field is a silent hole (the component claims to encapsulate nothing).
	// Require the field PRESENT on every component, and NON-EMPTY on the three
	// volatility-owning kinds (Manager/Engine/ResourceAccess), which by definition each name
	// the volatility they own. Client/Resource/Utility legitimately carry "" (a transport
	// entry point, a physical store, a cappuccino-machine utility own no volatility), so
	// their emptiness is surfaced as a read-back FINDING (SYS-ENCAPSULATES) rather than
	// hard-failed here: a committed system may carry empty-encapsulates clients and its
	// reads must never break.
	if err := requirePresent(obj, "encapsulates", label); err != nil {
		return err
	}
	if kind == CompManager || kind == CompEngine || kind == CompResourceAccess {
		if err := requireNonEmptyString(obj, "encapsulates", label); err != nil {
			return fmt.Errorf("%s is a %s and must name the volatility it encapsulates: %w",
				label, enumName(componentKindNames, kind), err)
		}
	}
	return nil
}

// requireComponentSurface holds a component's surface to the closed set (FPC W6). The two members
// it replaced, uiSurface and machineProtocol, are deleted rather than aliased: a document that
// still carries one would otherwise lose it silently on the next write, so it is refused by name.
func requireComponentSurface(obj map[string]json.RawMessage, label string) error {
	for _, retired := range []string{"uiSurface", "machineProtocol"} {
		if _, ok := obj[retired]; ok {
			return fmt.Errorf("%s carries %q, which no longer exists: a Client states one `surface` (web, rest, mcpTools or mcpApp)", label, retired)
		}
	}
	raw, ok := obj["surface"]
	if !ok || string(raw) == "null" {
		return nil
	}
	var surface string
	if err := json.Unmarshal(raw, &surface); err != nil {
		return fmt.Errorf("%s has a surface that is not a string: %w", label, err)
	}
	if _, err := projectmodel.ParseSurface(surface); err != nil {
		return fmt.Errorf("%s has an unrecognized surface: %w", label, err)
	}
	return nil
}

func requireSystemFields(raw []byte) error {
	var top struct {
		Components    []json.RawMessage `json:"components"`
		Relationships []json.RawMessage `json:"relationships"`
		DynamicViews  []json.RawMessage `json:"dynamicViews"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("the system model is not a JSON object: %w", err)
	}
	if len(top.Components) == 0 {
		return fmt.Errorf("the system model declares no components; a System must decompose into at least one component")
	}
	for i, cRaw := range top.Components {
		if err := requireComponentFields(cRaw, i); err != nil {
			return err
		}
	}
	for i, rRaw := range top.Relationships {
		if err := requireRelationshipFields(rRaw, fmt.Sprintf("relationship %d", i+1)); err != nil {
			return err
		}
	}
	for i, dvRaw := range top.DynamicViews {
		obj, err := rawObject(dvRaw)
		if err != nil {
			return fmt.Errorf("dynamic view %d is not a JSON object: %w", i+1, err)
		}
		label := fmt.Sprintf("dynamic view %d", i+1)
		if err := requireNonEmptyString(obj, "useCaseId", label); err != nil {
			return err
		}
		if err := requireDynamicViewSteps(obj, label); err != nil {
			return err
		}
	}
	return nil
}

// requireDynamicViewSteps enforces the step-keyed shape introduced by the
// call-chain realization model: every dynamic view step must carry a
// non-empty activityNodeId, and every call on a step must satisfy the same
// from/to/mode contract as a top-level relationship. Split out of
// requireSystemFields to keep that function's cyclomatic complexity within
// the project's gocyclo gate.
func requireDynamicViewSteps(obj map[string]json.RawMessage, label string) error {
	steps, ok := obj["steps"]
	if !ok || isJSONNull(steps) {
		return nil
	}
	var stepRaws []json.RawMessage
	if err := json.Unmarshal(steps, &stepRaws); err != nil {
		return fmt.Errorf("%s steps is not a JSON array: %w", label, err)
	}
	for j, sRaw := range stepRaws {
		sObj, err := rawObject(sRaw)
		if err != nil {
			return fmt.Errorf("%s step %d is not a JSON object: %w", label, j+1, err)
		}
		stepLabel := fmt.Sprintf("%s step %d", label, j+1)
		if err := requireNonEmptyString(sObj, "activityNodeId", stepLabel); err != nil {
			return err
		}
		calls, ok := sObj["calls"]
		if !ok || isJSONNull(calls) {
			continue
		}
		var callRaws []json.RawMessage
		if err := json.Unmarshal(calls, &callRaws); err != nil {
			return fmt.Errorf("%s calls is not a JSON array: %w", stepLabel, err)
		}
		for k, cRaw := range callRaws {
			callLabel := fmt.Sprintf("%s call %d", stepLabel, k+1)
			// Parsed once (requireActivityNodes' idiom: rawObject up front, every
			// subsequent check reads the same obj) rather than letting
			// requireRelationshipFields re-parse cRaw for its own from/to/mode
			// checks.
			cObj, err := rawObject(cRaw)
			if err != nil {
				return fmt.Errorf("%s is not a JSON object: %w", callLabel, err)
			}
			if err := requireRelationshipFieldsObj(cObj, callLabel); err != nil {
				return err
			}
			// TraceCall.Alt (rollout rulings 2026-07-31): optional alt-group tag, not on
			// the shared Relationship shape, so checked here rather than inside
			// requireRelationshipFieldsObj (which also validates top-level relationships
			// that have no alt field). Tolerant: absent is fine; wrong type is an error.
			if err := requireOptionalStringField(cObj, "alt", callLabel); err != nil {
				return err
			}
		}
	}
	return nil
}

// requireRelationshipFields enforces from/to/mode on one Relationship (a top-level edge
// or a dynamic-view edge). mode is the CallMode closed enum whose zero value (CallSync)
// would silently absorb an omitted field. Parses raw once and delegates to
// requireRelationshipFieldsObj; callers that already hold the parsed object (e.g. a
// dynamic-view call that also needs its optional alt field) should call that directly
// instead of re-parsing.
func requireRelationshipFields(raw json.RawMessage, label string) error {
	obj, err := rawObject(raw)
	if err != nil {
		return fmt.Errorf("%s is not a JSON object: %w", label, err)
	}
	return requireRelationshipFieldsObj(obj, label)
}

// requireRelationshipFieldsObj is requireRelationshipFields' check body, split out so a
// caller that already parsed the relationship object (requireDynamicViewSteps, which
// also reads the call's optional alt field) does the from/to/mode checks without a
// second rawObject parse of the same bytes.
func requireRelationshipFieldsObj(obj map[string]json.RawMessage, label string) error {
	if err := requireNonEmptyString(obj, "from", label); err != nil {
		return err
	}
	if err := requireNonEmptyString(obj, "to", label); err != nil {
		return err
	}
	if err := requirePresent(obj, "mode", label); err != nil {
		return err
	}
	var mode CallMode
	if err := json.Unmarshal(obj["mode"], &mode); err != nil {
		return fmt.Errorf("%s has an unrecognized mode: %w — use one of sync|queued|eventPubSub", label, err)
	}
	return nil
}

// requireCoreUseCasesFields enforces the CoreUseCases model's closed-enum surface: every
// use case's trigger + classification (both have real zero values — clientAction / core —
// that would silently absorb an omitted field) and every activity node's / edge's kind.
func requireCoreUseCasesFields(raw []byte) error {
	var top struct {
		Decisions []json.RawMessage `json:"decisions"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("the core use cases model is not a JSON object: %w", err)
	}
	for i, dRaw := range top.Decisions {
		dObj, err := rawObject(dRaw)
		if err != nil {
			return fmt.Errorf("use-case decision %d is not a JSON object: %w", i+1, err)
		}
		ucRaw, ok := dObj["useCase"]
		if !ok || isJSONNull(ucRaw) {
			return fmt.Errorf("use-case decision %d is missing its required \"useCase\" object", i+1)
		}
		uc, err := rawObject(ucRaw)
		if err != nil {
			return fmt.Errorf("use-case decision %d useCase is not a JSON object: %w", i+1, err)
		}
		label := useCaseLabel(uc, i)
		if err := requirePresent(uc, "trigger", label); err != nil {
			return err
		}
		var trig Trigger
		if err := json.Unmarshal(uc["trigger"], &trig); err != nil {
			return fmt.Errorf("%s has an unrecognized trigger: %w — use one of clientAction|timer|busMessage", label, err)
		}
		if err := requirePresent(uc, "classification", label); err != nil {
			return err
		}
		var class Classification
		if err := json.Unmarshal(uc["classification"], &class); err != nil {
			return fmt.Errorf("%s has an unrecognized classification: %w — use one of core|nonCore", label, err)
		}
		// UC-ACT-PRESENT (promoted 2026-07-05 from the advisory USECASE-ACTIVITY-MISSING
		// read-back finding to a WRITE-PATH block). The strict codec previously SKIPPED a
		// null activity here, letting a diagram-less use case commit. Every use case — core
		// AND nonCore variation — must now carry a non-null activity diagram with at least
		// one ENTRY (a start node, or a timeEvent/acceptEvent node with no incoming edge —
		// tier parity with methodcheck's activityHasEntryAndAction, framework-go/methodcheck/
		// rules_statevalidation.go, ratified 2026-07-30) and one action step;
		// requireActivityFields enforces the floor.
		act, ok := uc["activity"]
		if !ok || isJSONNull(act) {
			return fmt.Errorf("%s is missing its required activity diagram (activity is null); every use case must carry a non-empty activity diagram with an entry (a start node, or an edge-less timeEvent/acceptEvent) and at least one action step", label)
		}
		if err := requireActivityFields(act, label); err != nil {
			return err
		}
	}
	return nil
}

// requireActivityFields enforces the kind enum on every node and edge of a use case's
// activity diagram (ActivityNodeKind / EdgeKind both have real zero values — start /
// controlFlow — that would silently absorb an omitted field).
func requireActivityFields(raw json.RawMessage, ucLabel string) error {
	act, err := rawObject(raw)
	if err != nil {
		return fmt.Errorf("%s activity is not a JSON object: %w", ucLabel, err)
	}
	hasEntry, hasAction, err := requireActivityNodes(act, ucLabel)
	if err != nil {
		return err
	}
	// UC-ACT-PRESENT floor: a non-empty activity diagram carries at least one ENTRY — a
	// start node, OR a timeEvent/acceptEvent node with no incoming edge (tier parity with
	// methodcheck's activityHasEntryAndAction, framework-go/methodcheck/
	// rules_statevalidation.go, ratified 2026-07-30) — and one action step (App C 1c). The
	// write-path twin of the read-back activityDefect classifier in the systemdesign
	// Manager.
	if !hasEntry || !hasAction {
		return fmt.Errorf("%s activity diagram is structurally empty: it must contain at least one entry — a start node or an edge-less timeEvent/acceptEvent — and at least one action step", ucLabel)
	}
	return requireActivityEdges(act, ucLabel)
}

// requireActivityNodes validates every node's kind enum and reports whether the diagram
// carries an ENTRY (a start node, or a timeEvent/acceptEvent node with no incoming edge —
// see activityIncomingEdgeCounts) and an action node (the UC-ACT-PRESENT floor inputs).
func requireActivityNodes(act map[string]json.RawMessage, ucLabel string) (hasEntry, hasAction bool, err error) {
	incoming := activityIncomingEdgeCounts(act)
	var nodeRaws []json.RawMessage
	if nodes, ok := act["nodes"]; ok && !isJSONNull(nodes) {
		if e := json.Unmarshal(nodes, &nodeRaws); e != nil {
			return false, false, fmt.Errorf("%s activity nodes is not a JSON array: %w", ucLabel, e)
		}
	}
	for i, nRaw := range nodeRaws {
		obj, e := rawObject(nRaw)
		if e != nil {
			return false, false, fmt.Errorf("%s activity node %d is not a JSON object: %w", ucLabel, i+1, e)
		}
		label := fmt.Sprintf("%s activity node %d", ucLabel, i+1)
		if e := requirePresent(obj, "kind", label); e != nil {
			return false, false, e
		}
		var nk ActivityNodeKind
		if e := json.Unmarshal(obj["kind"], &nk); e != nil {
			return false, false, fmt.Errorf("%s has an unrecognized kind: %w", label, e)
		}
		if nk == NodeStart {
			hasEntry = true
		}
		if nk == NodeTimeEvent || nk == NodeAcceptEvent {
			var id string
			_ = json.Unmarshal(obj["id"], &id)
			if incoming[id] == 0 {
				hasEntry = true
			}
		}
		if nk == NodeAction {
			hasAction = true
		}
		// ActivityNode.DecidedBy (rollout rulings 2026-07-31): optional endpoint-resolving
		// string. Tolerant: absent is fine (old committed nodes have no decidedBy); wrong
		// type is an error. Legality (decision/switch-only, resolves to a real endpoint) is
		// CC-DECIDED-BY (methodcheck/designhealth), not this write-path shape validator.
		if e := requireOptionalStringField(obj, "decidedBy", label); e != nil {
			return false, false, e
		}
	}
	return hasEntry, hasAction, nil
}

// activityIncomingEdgeCounts returns, for each node ID targeted by an edge's "to", the
// number of edges pointing at it — used only to detect an edge-less UML event node (the
// entry alternative to a literal start node; tier parity with methodcheck's
// activityHasEntryAndAction, framework-go/methodcheck/rules_statevalidation.go, ratified
// 2026-07-30). Tolerant of a missing, null, or malformed edges array: the authoritative
// edge SHAPE validation is requireActivityEdges, called after the structural
// (entry+action) check succeeds, so a malformed edges array still surfaces its own error
// there.
func activityIncomingEdgeCounts(act map[string]json.RawMessage) map[string]int {
	incoming := map[string]int{}
	edges, ok := act["edges"]
	if !ok || isJSONNull(edges) {
		return incoming
	}
	var edgeRaws []json.RawMessage
	if err := json.Unmarshal(edges, &edgeRaws); err != nil {
		return incoming
	}
	for _, eRaw := range edgeRaws {
		obj, err := rawObject(eRaw)
		if err != nil {
			continue
		}
		var to string
		if err := json.Unmarshal(obj["to"], &to); err != nil {
			continue
		}
		incoming[to]++
	}
	return incoming
}

// requireActivityEdges validates every edge's kind enum and enforces UC-GUARD-LABEL (a
// guardedFlow edge must carry non-empty guard text).
func requireActivityEdges(act map[string]json.RawMessage, ucLabel string) error {
	edges, ok := act["edges"]
	if !ok || isJSONNull(edges) {
		return nil
	}
	var edgeRaws []json.RawMessage
	if err := json.Unmarshal(edges, &edgeRaws); err != nil {
		return fmt.Errorf("%s activity edges is not a JSON array: %w", ucLabel, err)
	}
	for i, eRaw := range edgeRaws {
		obj, err := rawObject(eRaw)
		if err != nil {
			return fmt.Errorf("%s activity edge %d is not a JSON object: %w", ucLabel, i+1, err)
		}
		label := fmt.Sprintf("%s activity edge %d", ucLabel, i+1)
		if err := requirePresent(obj, "kind", label); err != nil {
			return err
		}
		var ek EdgeKind
		if err := json.Unmarshal(obj["kind"], &ek); err != nil {
			return fmt.Errorf("%s has an unrecognized kind: %w", label, err)
		}
		// UC-GUARD-LABEL: a guardedFlow edge (the outgoing edge of a decision) must carry
		// non-empty guard text — an unlabeled guard makes the branch condition unreadable.
		// Plain controlFlow edges carry no guard.
		if ek == EdgeGuardedFlow {
			if err := requireNonEmptyString(obj, "guard", label); err != nil {
				return fmt.Errorf("%s is a guardedFlow edge and must carry non-empty guard text: %w", label, err)
			}
		}
	}
	return nil
}

// requireStandardCheckFields enforces STD-STATUS-EXPLICIT: every standard-check item
// must emit its status EXPLICITLY. CheckStatus's zero value is CheckPass, so an omitted
// "status" silently reads as PASS (the F81 class) — a failing or waived guideline would
// masquerade as satisfied. Demand the field present and a recognized enum on every item.
func requireStandardCheckFields(raw []byte) error {
	var top struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("the standard-check model is not a JSON object: %w", err)
	}
	for i, iRaw := range top.Items {
		obj, err := rawObject(iRaw)
		if err != nil {
			return fmt.Errorf("standard-check item %d is not a JSON object: %w", i+1, err)
		}
		label := checkItemLabel(obj, i)
		if err := requirePresent(obj, "status", label); err != nil {
			return err
		}
		var st CheckStatus
		if err := json.Unmarshal(obj["status"], &st); err != nil {
			return fmt.Errorf("%s has an unrecognized status: %w — use one of pass|waived|fail", label, err)
		}
	}
	return nil
}

// requireVolatilitiesFields enforces VOL-AXIS-EXPLICIT: every volatility must emit its
// axis EXPLICITLY. Axis's zero value is AxisSameCustomerOverTime, so an omitted "axis"
// silently reads as that axis (the F81 class) — a volatility placed on the wrong axis
// masquerades as deliberately placed. Demand the field present and a recognized enum on
// every item.
//
// It also guards the OPTIONAL rejected[] roster (the ch. 2 false-volatility record):
// each rejected candidate must carry a non-empty name, a non-empty reason, and an
// EXPLICIT recognized class — RejectionClass's zero value is variableNotVolatile, so an
// omitted "class" would silently file every rejection under that filter (the same F81
// zero-value hole axis closes above). An absent/null rejected field stays legal: older
// committed Volatilities carry no rejected roster and must keep decoding.
func requireVolatilitiesFields(raw []byte) error {
	var top struct {
		Items    []json.RawMessage `json:"items"`
		Rejected []json.RawMessage `json:"rejected"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("the volatilities model is not a JSON object: %w", err)
	}
	for i, iRaw := range top.Items {
		obj, err := rawObject(iRaw)
		if err != nil {
			return fmt.Errorf("volatility %d is not a JSON object: %w", i+1, err)
		}
		label := volatilityLabel(obj, i)
		if err := requirePresent(obj, "axis", label); err != nil {
			return err
		}
		var ax Axis
		if err := json.Unmarshal(obj["axis"], &ax); err != nil {
			return fmt.Errorf("%s has an unrecognized axis: %w — use one of sameCustomerOverTime|allCustomersAtOneTime", label, err)
		}
	}
	for i, rRaw := range top.Rejected {
		obj, err := rawObject(rRaw)
		if err != nil {
			return fmt.Errorf("rejected volatility %d is not a JSON object: %w", i+1, err)
		}
		label := rejectedVolatilityLabel(obj, i)
		if err := requireNonEmptyString(obj, "name", label); err != nil {
			return err
		}
		if err := requireNonEmptyString(obj, "reason", label); err != nil {
			return err
		}
		if err := requirePresent(obj, "class", label); err != nil {
			return err
		}
		var rc RejectionClass
		if err := json.Unmarshal(obj["class"], &rc); err != nil {
			return fmt.Errorf("%s has an unrecognized class: %w — use one of variableNotVolatile|natureOfTheBusiness|speculative|foldedInto", label, err)
		}
	}
	return nil
}

// ---- raw-JSON presence helpers ----

// rawObject decodes one JSON value into a key→raw map, so we can test key presence.
func rawObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	obj := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	return obj, nil
}

// requirePresent asserts key exists and is not JSON null.
func requirePresent(obj map[string]json.RawMessage, key, label string) error {
	v, ok := obj[key]
	if !ok || isJSONNull(v) {
		return fmt.Errorf("%s is missing required field %q — the strict codec would silently default the absent field to its enum zero value; emit an explicit value", label, key)
	}
	return nil
}

// requireNonEmptyString asserts key exists and is a non-empty (trimmed) JSON string.
func requireNonEmptyString(obj map[string]json.RawMessage, key, label string) error {
	if err := requirePresent(obj, key, label); err != nil {
		return err
	}
	var s string
	if err := json.Unmarshal(obj[key], &s); err != nil {
		return fmt.Errorf("%s field %q must be a string: %w", label, key, err)
	}
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("%s field %q must not be empty", label, key)
	}
	return nil
}

// requireOptionalStringField asserts that IF key is present and non-null, its value
// decodes as a JSON string. Absent or null is tolerant (the field is optional on the
// wire — old committed data without it must decode unchanged); only a wrong TYPE is
// an error. Used for the call-chain realization's optional endpoint-resolving fields
// (TraceCall.Alt, ActivityNode.DecidedBy) — neither has a real zero value to silently
// absorb an omission, so unlike requirePresent's fields there is nothing to enforce
// here beyond shape.
func requireOptionalStringField(obj map[string]json.RawMessage, key, label string) error {
	v, ok := obj[key]
	if !ok || isJSONNull(v) {
		return nil
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return fmt.Errorf("%s field %q must be a string: %w", label, key, err)
	}
	return nil
}

func isJSONNull(raw json.RawMessage) bool {
	return string(raw) == "null"
}

// componentLabel builds a stable, human-readable component label for error messages,
// preferring the emitted name.
func componentLabel(obj map[string]json.RawMessage, i int) string {
	if v, ok := obj["name"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			return fmt.Sprintf("component %d (%q)", i+1, s)
		}
	}
	return fmt.Sprintf("component %d", i+1)
}

// checkItemLabel builds a human label for a standard-check item, preferring its
// guideline text then its section.
func checkItemLabel(obj map[string]json.RawMessage, i int) string {
	for _, key := range []string{"guideline", "section"} {
		if v, ok := obj[key]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
				return fmt.Sprintf("standard-check item %d (%q)", i+1, s)
			}
		}
	}
	return fmt.Sprintf("standard-check item %d", i+1)
}

// volatilityLabel builds a human label for a volatility, preferring its name.
func volatilityLabel(obj map[string]json.RawMessage, i int) string {
	if v, ok := obj["name"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			return fmt.Sprintf("volatility %d (%q)", i+1, s)
		}
	}
	return fmt.Sprintf("volatility %d", i+1)
}

func rejectedVolatilityLabel(obj map[string]json.RawMessage, i int) string {
	if v, ok := obj["name"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			return fmt.Sprintf("rejected volatility %d (%q)", i+1, s)
		}
	}
	return fmt.Sprintf("rejected volatility %d", i+1)
}

func useCaseLabel(obj map[string]json.RawMessage, i int) string {
	if v, ok := obj["name"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			return fmt.Sprintf("use case %d (%q)", i+1, s)
		}
	}
	return fmt.Sprintf("use case %d", i+1)
}

// enumName renders an ordinal enum value as its wire name for error messages, falling
// back to the ordinal if unnamed.
func enumName[T ~int](names map[T]string, v T) string {
	if n, ok := names[v]; ok {
		return n
	}
	return fmt.Sprintf("%d", int(v))
}

// slotcodec.go holds the SUBSTRATE-NEUTRAL slot codec + the shared write-path helpers
// the git store (gitstore.go) builds on. It was carved out of the retired Postgres
// store (postgres.go) so the git substrate keeps the one canonical slot encoding: a
// model written by either store round-trips identically.
//
// ArtifactModel is an INTERFACE, so round-tripping it needs a kind-discriminated
// envelope: each populated slot is stored as {status, notes, kind, model} where
// `model` is the concrete typed model's own JSON. On read we switch on the stored kind
// to unmarshal into the right concrete *Xxx and assign it to the named slot.

// slotJSON is the on-infrastructure JSON shape for one populated ArtifactSlot.
// The kind discriminator lets the read codec pick the concrete model type and
// the destination slot. model is the concrete model's own json.Marshal output.
type slotJSON struct {
	Status int             `json:"status"`
	Notes  string          `json:"notes,omitempty"`
	Kind   int             `json:"kind"`
	Model  json.RawMessage `json:"model,omitempty"`
	// CritiqueVerdict / CritiqueNotes are the additive, optional, defaulted-empty
	// PM-critique read-back carrier (D-MSD-Δ amendment, ArtifactSlot doc). omitempty
	// keeps the on-disk shape byte-identical for every slot a critique never touched.
	CritiqueVerdict string `json:"critiqueVerdict,omitempty"`
	CritiqueNotes   string `json:"critiqueNotes,omitempty"`
	// ReviewThread is the DURABLE review ledger for this slot (the review-ledger
	// feature, founder-ratified 2026-07-05): the ordered, server-minted, round-stamped
	// per-comment record that replaces the ephemeral client-only comment model. Unlike
	// the CritiqueVerdict/CritiqueNotes carrier (cleared on every stage / status
	// transition), the thread is DURABLE — it accumulates across redraft rounds and
	// survives Stage/Reject/Withdraw so a reviewer always sees the full comment history
	// (and each comment's response/status). omitempty keeps the on-disk shape
	// byte-identical for every slot the ledger never touched.
	ReviewThread []ReviewComment `json:"reviewThread,omitempty"`
	// Revisions counts how many times this slot has been COMMITTED (F38 amendments,
	// founder ruling 2026-07-05); the FIRST commit yields 1. Bumped on every
	// CommitArtifact (commitTransition); it is the source for the AMENDMENT index a
	// reopening seeds into the new session's branch (…-amend-N). RULE: a COMMITTED slot is
	// always >= 1. Slots committed BEFORE this field existed persist as 0 (omitempty) and
	// are GRANDFATHERED to 1 on read (decodeSlotsMap) — a committed artifact is by
	// definition revision 1. This keeps the amendment index (max(1,Revisions)) and the
	// commit bump monotonic and -amend-N branch names unique even for pre-field slots (a
	// pre-field re-commit reads base 1 → ++ → lands at 2). omitempty keeps the on-disk
	// shape byte-identical for slots that were never committed (which stay 0).
	Revisions int64 `json:"revisions,omitempty"`
	// StaleBasis is set true on an already-COMMITTED slot when an UPSTREAM artifact it
	// depends on re-commits (an amendment shifted its basis, F38). It is a NON-blocking
	// UI signal — never an auto-invalidate/auto-redraft — cleared when THIS slot itself
	// re-commits (its own amendment is the reconcile). omitempty keeps the on-disk shape
	// byte-identical for slots that are not stale.
	StaleBasis bool `json:"staleBasis,omitempty"`
	// StaleBasisCause is the ADDITIVE record of WHY this slot went stale (the upstream slot
	// kind + its new revision after the amendment). Set alongside StaleBasis in
	// commitTransition, cleared alongside it when THIS slot re-commits. nil (omitempty) for
	// non-stale slots AND for slots that went stale before this field existed (no
	// migration — absent cause is allowed). Keeps the on-disk shape byte-identical for
	// every untouched slot.
	StaleBasisCause *StaleCause `json:"staleBasisCause,omitempty"`
	// Provenance is the ADDITIVE commit-provenance record (PM-P2-4): who committed / when /
	// which rail drafted it, captured at the approve→commit transition. Set in
	// commitTransition when the commit path supplied it (the provenance extension), refreshed
	// on every commit. nil (omitempty) for uncommitted slots AND for slots committed before
	// this field existed (no back-fill — absent provenance is allowed). Keeps the on-disk
	// shape byte-identical for every untouched slot.
	Provenance *Provenance `json:"provenance,omitempty"`
}

// slotEntry pairs a named-slot accessor with the kind that selects it. The
// ordered list is the single source of truth for the named-slot ↔ kind mapping
// used by both the read codec and the write-path slot routing.
type slotEntry struct {
	kind ArtifactKind
	ptr  func(p *Project) *ArtifactSlot
}

// slotTable enumerates every named slot on Project paired with its kind.
// Iterated to encode (all populated slots) and indexed by kind to route a write.
func slotTable() []slotEntry {
	return []slotEntry{
		{KindMission, func(p *Project) *ArtifactSlot { return &p.Mission }},
		{KindGlossary, func(p *Project) *ArtifactSlot { return &p.Glossary }},
		{KindScrubbedRequirements, func(p *Project) *ArtifactSlot { return &p.ScrubbedRequirements }},
		{KindVolatilities, func(p *Project) *ArtifactSlot { return &p.Volatilities }},
		{KindCoreUseCases, func(p *Project) *ArtifactSlot { return &p.CoreUseCases }},
		{KindSystem, func(p *Project) *ArtifactSlot { return &p.SystemDesign }},
		{KindOperationalConcepts, func(p *Project) *ArtifactSlot { return &p.OperationalConcepts }},
		{KindStandardCheck, func(p *Project) *ArtifactSlot { return &p.StandardCheck }},
		{KindPlanningAssumptions, func(p *Project) *ArtifactSlot { return &p.PlanningAssumptions }},
		{KindActivityList, func(p *Project) *ArtifactSlot { return &p.ActivityList }},
		{KindNetwork, func(p *Project) *ArtifactSlot { return &p.Network }},
		{KindNormalSolution, func(p *Project) *ArtifactSlot { return &p.NormalSolution }},
		{KindSubcriticalSolution, func(p *Project) *ArtifactSlot { return &p.SubcriticalSolution }},
		{KindCompressedSolution, func(p *Project) *ArtifactSlot { return &p.CompressedSolution }},
		{KindDecompressedSolution, func(p *Project) *ArtifactSlot { return &p.DecompressedSolution }},
		{KindRiskModel, func(p *Project) *ArtifactSlot { return &p.RiskModel }},
		{KindSdpReview, func(p *Project) *ArtifactSlot { return &p.SdpReview }},
	}
}

// slotPtr returns the named-slot accessor for kind, or false if kind names no
// known slot (an unrepresentable case given the closed enum, guarded anyway).
func slotPtr(p *Project, kind ArtifactKind) (*ArtifactSlot, bool) {
	for _, e := range slotTable() {
		if e.kind == kind {
			return e.ptr(p), true
		}
	}
	return nil, false
}

// encodeSlotsMap is the substrate-neutral slot codec: it returns the kind-keyed
// slotJSON map both substrates embed, so a slot serialises identically across either
// store (a model written by one substrate round-trips through the other).
func encodeSlotsMap(p *Project) (map[string]slotJSON, error) {
	out := map[string]slotJSON{}
	for _, e := range slotTable() {
		slot := e.ptr(p)
		if slot.Status == ReviewNone {
			continue
		}
		entry := slotJSON{
			Status:          int(slot.Status),
			Notes:           slot.Notes,
			Kind:            int(e.kind),
			CritiqueVerdict: slot.CritiqueVerdict,
			CritiqueNotes:   slot.CritiqueNotes,
			ReviewThread:    slot.ReviewThread,
			Revisions:       slot.Revisions,
			StaleBasis:      slot.StaleBasis,
			StaleBasisCause: slot.StaleBasisCause,
			Provenance:      slot.Provenance,
		}
		if slot.Model != nil {
			mb, err := json.Marshal(slot.Model)
			if err != nil {
				return nil, fmt.Errorf("encode slot %s model: %w", e.kind, err)
			}
			entry.Model = mb
		}
		out[fmt.Sprintf("%d", int(e.kind))] = entry
	}
	return out, nil
}

// decodeSlotsMap is the substrate-neutral slot decoder (the inverse of encodeSlotsMap).
func decodeSlotsMap(w map[string]slotJSON, p *Project) error {
	for _, entry := range w {
		kind := ArtifactKind(entry.Kind)
		slot, ok := slotPtr(p, kind)
		if !ok {
			return fmt.Errorf("decode slots: unknown kind ordinal %d", entry.Kind)
		}
		slot.Status = ArtifactReviewStatus(entry.Status)
		slot.Notes = entry.Notes
		slot.CritiqueVerdict = entry.CritiqueVerdict
		slot.CritiqueNotes = entry.CritiqueNotes
		slot.ReviewThread = entry.ReviewThread
		slot.Revisions = entry.Revisions
		// PRE-FIELD GRANDFATHER (F38 follow-up 2026-07-05): a slot committed BEFORE the
		// Revisions field existed reads back as 0 (the zero-value / omitempty gap), yet a
		// committed artifact is by definition at least revision 1. Normalize it to 1 on read
		// so every Revisions consumer is consistent: the amendment index (max(1,Revisions))
		// selects a real -amend-N branch, and commitTransition's ++ lands a pre-field
		// re-commit at 2 (base read as 1 → ++), keeping successive -amend-N names unique. A
		// never-committed slot (Status != Committed) is left at 0 so its FIRST commit still
		// lands at 1. This is a lazy migration: the value persists as 1 on the next aggregate
		// write.
		if slot.Status == ReviewCommitted && slot.Revisions == 0 {
			slot.Revisions = 1
		}
		slot.StaleBasis = entry.StaleBasis
		slot.StaleBasisCause = entry.StaleBasisCause
		slot.Provenance = entry.Provenance
		if len(entry.Model) > 0 {
			model, ok := NewModelForKind(kind)
			if !ok {
				return fmt.Errorf("decode slots: no model type for kind %s", kind)
			}
			if err := json.Unmarshal(entry.Model, model); err != nil {
				return fmt.Errorf("decode slot %s model: %w", kind, err)
			}
			// F81 ZERO-VALUE HOLE: encoding/json never invokes an enum's UnmarshalJSON for
			// an ABSENT field, so a component that omits "layer"/"kind" (or a use case that
			// omits "trigger"/"classification") decodes to the enum zero value with no error.
			// Reject a committed model carrying such a defaulted-required field on read-back
			// with the SAME strictness the write path (putDraftModel) applies, so the two
			// never disagree. Only enforced for populated slots (len(entry.Model) > 0).
			if err := RequireModelFields(kind, entry.Model); err != nil {
				return fmt.Errorf("decode slot %s model: %w", kind, err)
			}
			// FIX-007 CONTRACT-KEY INVARIANT: the read-back half of the stamp
			// FinalizeDraftModel applies — a stored System whose keys are not exactly
			// ContractKeyFor's is refused, with the SAME strictness the write path applies.
			if err := requireSystemContractKeys(model); err != nil {
				return fmt.Errorf("decode slot %s model: %w", kind, err)
			}
			// Restore Solution SlotKind: the four share one concrete type; the
			// destination slot's kind is authoritative.
			if sol, isSol := model.(*Solution); isSol {
				sol.SlotKind = kind
			}
			slot.Model = model
		}
	}
	return nil
}

// statusTransition builds the pure in-memory transition for commit/reject/withdraw:
// a status flip on the slot named by kind, keeping the model already staged there.
// ContractMisuse if the slot is unpopulated (no model was ever staged).
func statusTransition(op string, kind ArtifactKind, to ArtifactReviewStatus, notes string) func(*Project) error {
	return func(p *Project) error {
		slot, ok := slotPtr(p, kind)
		if !ok {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf("projectstate.%s: unknown kind %s", op, kind))
		}
		if slot.Status == ReviewNone || slot.Model == nil {
			return fwra.New(fwra.ContractMisuse, fmt.Sprintf("projectstate.%s: slot %s is unpopulated (stage a model first)", op, kind))
		}
		slot.Status = to
		slot.Notes = notes
		// Clear the PM-critique read-back carrier on every status transition.
		slot.CritiqueVerdict = ""
		slot.CritiqueNotes = ""
		return nil
	}
}

// commitTransition is the CommitArtifact-specific transition (F38 amendments/staleness). It
// flips the slot to ReviewCommitted (the statusTransition contract) and then, in the SAME
// atomic mutation over the whole Project:
//   - bumps the committed slot's Revisions (the count of commits; the amendment index a
//     reopening seeds into the next session's …-amend-N branch),
//   - CLEARS the committed slot's own StaleBasis (re-committing IS the reconcile), and
//   - sets StaleBasis=true on every ALREADY-committed DOWNSTREAM slot (its basis shifted).
//
// A FIRST commit USED TO BE a no-op for the downstream marking, because no downstream slot
// could be committed yet. That stopped being true on 2026-10-02: project BIRTH now commits
// slots 9 and 10 with the derived design prefix (delivery.seedDesignPrefixPlan), so the
// FIRST commit of every Phase-1 slot flags those two stale, with a StaleCause naming it.
// That is the correct answer — the plan's basis genuinely did shift — and M0's own
// re-commit of all eight Phase-2 slots reconciles every one of them before the seal. The
// one place it is VISIBLE is a manual, pre-M0 AdvanceToConstruction, which refuses with
// "committed artifact(s) are stale" rather than naming the Phase-2 slots still missing;
// the verdict (refuse) is unchanged, only the stated reason.
//
// prov carries the ADDITIVE commit-provenance record (PM-P2-4). When non-nil it is stamped
// onto the committed slot (refreshing any prior provenance on a re-commit); a nil prov (the
// plain CommitArtifact path / a substrate that records no provenance) leaves the slot's
// provenance untouched — absent provenance is allowed.
func commitTransition(kind ArtifactKind, prov *Provenance) func(*Project) error {
	flip := statusTransition("CommitArtifact", kind, ReviewCommitted, "")
	return func(p *Project) error {
		if err := flip(p); err != nil {
			return err
		}
		slot, _ := slotPtr(p, kind)
		// Stamp the commit provenance (PM-P2-4) when the commit path supplied it.
		if prov != nil {
			slot.Provenance = prov
		}
		// Bump the commit count. First commit: 0 → 1. A re-commit (amendment) bumps from
		// the prior count; pre-field committed bases are grandfathered to 1 on read
		// (decodeSlotsMap / ArtifactSlot.Revisions doc), so a pre-field slot's first
		// re-commit lands at 2 — keeping successive -amend-N branch names unique.
		slot.Revisions++
		// Re-committing IS the reconcile: clear this slot's own staleness AND its cause.
		slot.StaleBasis = false
		slot.StaleBasisCause = nil
		// Flag every already-committed downstream slot stale, and RECORD THE CAUSE (this
		// upstream kind + its new revision) so the read model can name what shifted. This
		// is REACHABLE ON A FIRST COMMIT since project birth began committing slots 9/10 —
		// see the note on this function.
		cause := &StaleCause{UpstreamKind: kind.WireName(), UpstreamRevision: slot.Revisions}
		for _, dk := range downstreamKinds(kind) {
			if ds, ok := slotPtr(p, dk); ok && ds.Status == ReviewCommitted {
				ds.StaleBasis = true
				ds.StaleBasisCause = cause
			}
		}
		return nil
	}
}

// mutationMode tunes how a store's applyMutation treats the brand-new-row case.
type mutationMode int

const (
	// modeUpsert is the legacy default: an absent row at expectedVersion 0 is
	// created (the slot verbs are tolerant of being the first write).
	modeUpsert mutationMode = iota
	// modeRequireExisting fails with fwra.NotFound when no row exists. Used by
	// verbs that may only run on an already-created project (SetResearchInput).
	modeRequireExisting
	// modeCreateOnly fails with fwra.Conflict when a row already exists. Used by
	// CreateProject so a project is born exactly once.
	modeCreateOnly
)

// This file gives every closed ordinal enum the SPA reads a STRING wire encoding:
// MarshalJSON emits the canonical camelCase name; UnmarshalJSON accepts that name
// AND (for backward compatibility) a bare integer ordinal — so the architect-role
// draft prompts that still emit integer ordinals, and any previously-persisted
// JSONB payload written before this string encoding existed, keep decoding. The
// artifactValidationEngine reads these enums IN-MEMORY (Go values), so it is
// unaffected by the JSON encoding.
//
// The (name→ordinal, ordinal→name) tables are the single source of truth per enum;
// the camelCase names match the OpenAPI string-enum schemas exactly.

// marshalEnum encodes an ordinal enum value as its string name.
func marshalEnum[T ~int](v T, names map[T]string, what string) ([]byte, error) {
	name, ok := names[v]
	if !ok {
		return nil, fmt.Errorf("projectstate: %s(%d) has no wire name", what, int(v))
	}
	return json.Marshal(name)
}

// unmarshalEnum decodes a string name (or legacy integer ordinal) into an ordinal enum.
func unmarshalEnum[T ~int](data []byte, byName map[string]T, what string) (T, error) {
	var zero T
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		v, ok := byName[name]
		if !ok {
			return zero, fmt.Errorf("projectstate: %q is not a recognized %s wire name", name, what)
		}
		return v, nil
	}
	var ordinal int
	if err := json.Unmarshal(data, &ordinal); err != nil {
		return zero, fmt.Errorf("projectstate: %s must be a string wire name or integer ordinal: %w", what, err)
	}
	return T(ordinal), nil
}

// invert builds a name→value table from a value→name table once at init.
func invert[T ~int](names map[T]string) map[string]T {
	m := make(map[string]T, len(names))
	for v, n := range names {
		m[n] = v
	}
	return m
}

// ---- Axis ----

var axisNames = map[Axis]string{
	AxisSameCustomerOverTime:  "sameCustomerOverTime",
	AxisAllCustomersAtOneTime: "allCustomersAtOneTime",
}
var axisByName = invert(axisNames)

// MarshalJSON encodes the Axis as its camelCase wire name.
func (a Axis) MarshalJSON() ([]byte, error) { return marshalEnum(a, axisNames, "Axis") }

// UnmarshalJSON decodes a wire name (or legacy ordinal) into an Axis.
func (a *Axis) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, axisByName, "Axis")
	if err != nil {
		return err
	}
	*a = v
	return nil
}

// ---- RejectionClass ----

var rejectionClassNames = map[RejectionClass]string{
	RejectionVariableNotVolatile: "variableNotVolatile",
	RejectionNatureOfTheBusiness: "natureOfTheBusiness",
	RejectionSpeculative:         "speculative",
	RejectionFoldedInto:          "foldedInto",
}
var rejectionClassByName = invert(rejectionClassNames)

// MarshalJSON encodes the RejectionClass as its camelCase wire name.
func (r RejectionClass) MarshalJSON() ([]byte, error) {
	return marshalEnum(r, rejectionClassNames, "RejectionClass")
}

// UnmarshalJSON decodes a wire name (or legacy ordinal) into a RejectionClass.
func (r *RejectionClass) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, rejectionClassByName, "RejectionClass")
	if err != nil {
		return err
	}
	*r = v
	return nil
}

// ---- CheckStatus ----

var checkStatusNames = map[CheckStatus]string{
	CheckPass:   "pass",
	CheckWaived: "waived",
	CheckFail:   "fail",
}
var checkStatusByName = invert(checkStatusNames)

// MarshalJSON encodes the CheckStatus as its camelCase wire name.
func (c CheckStatus) MarshalJSON() ([]byte, error) {
	return marshalEnum(c, checkStatusNames, "CheckStatus")
}

// UnmarshalJSON decodes a wire name (or legacy ordinal) into a CheckStatus.
func (c *CheckStatus) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, checkStatusByName, "CheckStatus")
	if err != nil {
		return err
	}
	*c = v
	return nil
}

// ---- ComponentKind ----

var componentKindNames = map[ComponentKind]string{
	CompClient:         "client",
	CompManager:        "manager",
	CompEngine:         "engine",
	CompResourceAccess: "resourceAccess",
	CompResource:       "resource",
	CompUtility:        "utility",
}
var componentKindByName = invert(componentKindNames)

// String returns the ComponentKind's camelCase wire name — the same name the
// JSON encoding uses, so callers mapping this aggregate onto the platform's
// string-typed model do not re-derive the vocabulary.
func (k ComponentKind) String() string { return enumName(componentKindNames, k) }

// MarshalJSON encodes the ComponentKind as its camelCase wire name.
func (k ComponentKind) MarshalJSON() ([]byte, error) {
	return marshalEnum(k, componentKindNames, "ComponentKind")
}

// UnmarshalJSON decodes a wire name (or legacy ordinal) into a ComponentKind.
func (k *ComponentKind) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, componentKindByName, "ComponentKind")
	if err != nil {
		return err
	}
	*k = v
	return nil
}

// ---- Layer ----

var layerNames = map[Layer]string{
	LayerClient:         "client",
	LayerManager:        "manager",
	LayerEngine:         "engine",
	LayerResourceAccess: "resourceAccess",
	LayerResource:       "resource",
	LayerUtility:        "utility",
}
var layerByName = invert(layerNames)

// String returns the canonical lowercase layer name — the same spelling layerNames
// carries on the wire. Defined so callers OUTSIDE this package (the construction
// Manager hydrating an activity's layer from its component) can name a Layer
// without reaching for the unexported map.
func (l Layer) String() string { return enumName(layerNames, l) }

// MarshalJSON encodes the Layer as its camelCase wire name.
func (l Layer) MarshalJSON() ([]byte, error) { return marshalEnum(l, layerNames, "Layer") }

// UnmarshalJSON decodes a wire name (or legacy ordinal) into a Layer.
func (l *Layer) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, layerByName, "Layer")
	if err != nil {
		return err
	}
	*l = v
	return nil
}

// ---- CallMode ----

var callModeNames = map[CallMode]string{
	CallSync:        "sync",
	CallQueued:      "queued",
	CallEventPubSub: "eventPubSub",
}
var callModeByName = invert(callModeNames)

// String returns the CallMode's camelCase wire name.
func (m CallMode) String() string { return enumName(callModeNames, m) }

// MarshalJSON encodes the CallMode as its camelCase wire name.
func (m CallMode) MarshalJSON() ([]byte, error) { return marshalEnum(m, callModeNames, "CallMode") }

// UnmarshalJSON decodes a wire name (or legacy ordinal) into a CallMode.
func (m *CallMode) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, callModeByName, "CallMode")
	if err != nil {
		return err
	}
	*m = v
	return nil
}

// ---- Trigger ----

var triggerNames = map[Trigger]string{
	TriggerClientAction: "clientAction",
	TriggerTimer:        "timer",
	TriggerBusMessage:   "busMessage",
}
var triggerByName = invert(triggerNames)

// MarshalJSON encodes the Trigger as its camelCase wire name.
func (t Trigger) MarshalJSON() ([]byte, error) { return marshalEnum(t, triggerNames, "Trigger") }

// UnmarshalJSON decodes a wire name (or legacy ordinal) into a Trigger.
func (t *Trigger) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, triggerByName, "Trigger")
	if err != nil {
		return err
	}
	*t = v
	return nil
}

// ---- Classification ----

var classificationNames = map[Classification]string{
	ClassCore:    "core",
	ClassNonCore: "nonCore",
}
var classificationByName = invert(classificationNames)

// MarshalJSON encodes the Classification as its camelCase wire name.
func (c Classification) MarshalJSON() ([]byte, error) {
	return marshalEnum(c, classificationNames, "Classification")
}

// UnmarshalJSON decodes a wire name (or legacy ordinal) into a Classification.
func (c *Classification) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, classificationByName, "Classification")
	if err != nil {
		return err
	}
	*c = v
	return nil
}

// ---- ActivityNodeKind ----

var activityNodeKindNames = map[ActivityNodeKind]string{
	NodeStart:         "start",
	NodeAction:        "action",
	NodeDecision:      "decision",
	NodeMerge:         "merge",
	NodeFork:          "fork",
	NodeJoin:          "join",
	NodeEnd:           "end",
	NodeSwimLane:      "swimLane",
	NodeNote:          "note",
	NodeLoop:          "loop",
	NodeSwitch:        "switch",
	NodeGoto:          "goto",
	NodeInterruptEdge: "interruptEdge",
	NodeTimeEvent:     "timeEvent",
	NodeAcceptEvent:   "acceptEvent",
	NodeSendSignal:    "sendSignal",
}
var activityNodeKindByName = invert(activityNodeKindNames)

// MarshalJSON encodes the ActivityNodeKind as its camelCase wire name.
func (k ActivityNodeKind) MarshalJSON() ([]byte, error) {
	return marshalEnum(k, activityNodeKindNames, "ActivityNodeKind")
}

// UnmarshalJSON decodes a wire name (or legacy ordinal) into an ActivityNodeKind.
func (k *ActivityNodeKind) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, activityNodeKindByName, "ActivityNodeKind")
	if err != nil {
		return err
	}
	*k = v
	return nil
}

// ---- DeliveryStyle ----

var deliveryStyleNames = map[DeliveryStyle]string{
	StyleCloud: "cloud",
	StyleLocal: "local",
	StyleBoth:  "both",
}
var deliveryStyleByName = invert(deliveryStyleNames)

// String returns the DeliveryStyle's camelCase wire name.
func (s DeliveryStyle) String() string { return enumName(deliveryStyleNames, s) }

// MarshalJSON encodes the DeliveryStyle as its camelCase wire name.
func (s DeliveryStyle) MarshalJSON() ([]byte, error) {
	return marshalEnum(s, deliveryStyleNames, "DeliveryStyle")
}

// UnmarshalJSON decodes a wire name (or legacy ordinal) into a DeliveryStyle.
func (s *DeliveryStyle) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, deliveryStyleByName, "DeliveryStyle")
	if err != nil {
		return err
	}
	*s = v
	return nil
}

// ---- DeploymentProfile ----

var deploymentProfileNames = map[DeploymentProfile]string{
	ProfileCloud: "cloud",
	ProfileLocal: "local",
	ProfileTest:  "test",
}
var deploymentProfileByName = invert(deploymentProfileNames)

// String returns the DeploymentProfile's camelCase wire name.
func (p DeploymentProfile) String() string { return enumName(deploymentProfileNames, p) }

// MarshalJSON encodes the DeploymentProfile as its camelCase wire name.
func (p DeploymentProfile) MarshalJSON() ([]byte, error) {
	return marshalEnum(p, deploymentProfileNames, "DeploymentProfile")
}

// UnmarshalJSON decodes a wire name (or legacy ordinal) into a DeploymentProfile.
func (p *DeploymentProfile) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, deploymentProfileByName, "DeploymentProfile")
	if err != nil {
		return err
	}
	*p = v
	return nil
}

// ---- EdgeKind ----

var edgeKindNames = map[EdgeKind]string{
	EdgeControlFlow: "controlFlow",
	EdgeGuardedFlow: "guardedFlow",
}
var edgeKindByName = invert(edgeKindNames)

// MarshalJSON encodes the EdgeKind as its camelCase wire name.
func (k EdgeKind) MarshalJSON() ([]byte, error) { return marshalEnum(k, edgeKindNames, "EdgeKind") }

// UnmarshalJSON decodes a wire name (or legacy ordinal) into an EdgeKind.
func (k *EdgeKind) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, edgeKindByName, "EdgeKind")
	if err != nil {
		return err
	}
	*k = v
	return nil
}

// ---- ActivityType ----

var activityTypeNames = map[ActivityType]string{
	ActivityTypeService:       "service",
	ActivityTypeFrontend:      "frontend",
	ActivityTypeTesting:       "testing",
	ActivityTypeDeployment:    "deployment",
	ActivityTypeDocumentation: "documentation",
	ActivityTypeUIDesign:      "uiDesign",
	ActivityTypeIntegration:   "integration",
	ActivityTypeRequirements:  "requirements",
	ActivityTypeArchitecture:  "architecture",
	ActivityTypeProjectDesign: "projectDesign",
	ActivityTypeMachineClient: "machineClient",
	// The use-case acceptance milestone (M-ACCEPT, Amendment C): a zero-effort node whose one work
	// task is a venue job.
	ActivityTypeMilestone: "milestone",
}
var activityTypeByName = invert(activityTypeNames)

// MarshalJSON encodes the ActivityType as its canonical wire name.
func (t ActivityType) MarshalJSON() ([]byte, error) {
	return marshalEnum(t, activityTypeNames, "ActivityType")
}

// UnmarshalJSON decodes a wire name (or legacy integer ordinal) into an ActivityType.
// The legacy-ordinal path ensures existing project.json Kind values (0=service,
// 1=frontend, 2=testing) continue to decode correctly after the rename.
func (t *ActivityType) UnmarshalJSON(data []byte) error {
	v, err := unmarshalEnum(data, activityTypeByName, "ActivityType")
	if err != nil {
		return err
	}
	*t = v
	return nil
}

// ---- TestingVariant ----

// "plan" (N-STP, ordinal 0) and "systemTest" (N-IT, ordinal 3) are RETIRED
// (deterministic component testing, spec §7): neither is a testing variant again and
// ordinal 3 is never reused. Ordinal 0 is the zero value, TestVariantNone: what every
// non-testing activity carries. It is declared in the contract — the F81 wire-map gate
// requires the map and the contract to agree — because it has to cross a wire: the
// construction workflow hands (type, variant) to its Temporal activities as positional
// arguments, where no `omitempty` hides a zero. "systemTest" is not accepted on decode;
// a stored "systemTest" is the retired artifact's row and fails loudly.
var testingVariantNames = map[TestingVariant]string{
	TestVariantNone:      "none",
	TestVariantHarness:   "harness",
	TestVariantPerf:      "perf",
	TestVariantQAProcess: "qaProcess",
	// The acceptance test plan (N-ATP, Amendment C): the residual use-case plan, one per project.
	TestVariantAcceptancePlan: "acceptancePlan",
	// The acceptance milestone's run (M-ACCEPT): the lifecycle key of a milestone is spelled
	// milestone:<variant>, as a testing key is testing:<variant>.
	TestVariantAcceptance: "acceptance",
}
var testingVariantByName = invert(testingVariantNames)

// MarshalJSON encodes the TestingVariant as its canonical wire name.
func (v TestingVariant) MarshalJSON() ([]byte, error) {
	return marshalEnum(v, testingVariantNames, "TestingVariant")
}

// UnmarshalJSON decodes a wire name (or legacy integer ordinal) into a TestingVariant.
func (v *TestingVariant) UnmarshalJSON(data []byte) error {
	got, err := unmarshalEnum(data, testingVariantByName, "TestingVariant")
	if err != nil {
		return err
	}
	*v = got
	return nil
}

// activityconstructionstatus.go holds the per-activity construction head-state types
// (Task 1: seed-archistrator-design-state). It mirrors the gitactivitystatus.go
// pattern precisely: a typed enum + a status record keyed by ActivityID, stored in
// Project.ActivityExecution, populated only in Phase 3.
//
// DESIGN: this is the dry-run construction pump's foundation. The Phase enum captures
// the coarse lifecycle (not started / running / done); the timestamps (StartedAt,
// CompletedAt) are SERVER-RESOLVED at commit time (this is RA code, time.Now() is fine
// here — no Temporal). The map is lazily allocated: nil until the first Record* verb.

// ActivityConstructionPhase is the coarse per-activity construction lifecycle.

// ActivityConstructionNotStarted is the zero value — the activity has not yet
// been dispatched by the construction pump.

// ActivityConstructionRunning — the activity's construction agent is in progress.

// ActivityConstructionDone — the activity's construction completed (agent finished).

// ActivityConstructionFailed — the activity's construction reached a terminal
// FAILURE (a cancelled/failed/timed-out pipeline, an exhausted variance budget, or
// an escalation that timed out). Distinct from Done: the work did NOT integrate.
// This is a STORED terminal — the CoarsePhase deriver short-circuits on it so it is
// never recomputed back to Running/Done (see CoarsePhase's guard).

// ActivityConstructionCompletedNotLanded — the activity recorded its binary exit and
// then FAILED TO LAND IT: the merge tail broke after finalizeActivity had already
// written CompletedAt. It is APPENDED at ordinal 4 because ordinals 0-3 are wire values
// in every committed project and this repo renumbers nothing.
//
// It is DERIVED, never stored, and it is derived from TailFailureDetail — the third head
// fact — rather than from a re-meaning of FailureReason/FailureDetail, whose pair every
// reader and every write site assumes. A Completed row carrying a failureReason is a
// contradiction; a Completed row carrying a tail failure is an honest and different
// thing, and this is the word for it. Stage 4b3 Task 8 adds the vocabulary; Task 9 writes
// the fact and derives the node.

// String returns the canonical wire name for the construction phase (used in JSON
// and log output). Mirrors CICheckState.String() and ActivityOutcome.String().
func (p ActivityConstructionPhase) String() string {
	switch p {
	case ActivityConstructionRunning:
		return "running"
	case ActivityConstructionDone:
		return "done"
	case ActivityConstructionFailed:
		return "failed"
	case ActivityConstructionCompletedNotLanded:
		return "completedNotLanded"
	case ActivityConstructionNotStarted:
		return "notStarted"
	}
	// Unreachable for the five defined ActivityConstructionPhase values above (the
	// exhaustive linter enforces that every real variant has its own case); kept
	// as a defensive fallback for an out-of-range ordinal.
	return "notStarted"
}

// FailureReason is the closed enum of terminal-failure causes recorded on an
// activity's construction head-state when it reaches ActivityConstructionFailed.
// It lets the console explain WHY the activity is no longer pending (a cancelled
// run, an exhausted retry budget, an escalation nobody answered, …) rather than
// leaving it stuck Running forever.

// FailureReasonUnknown is the zero value (no failure recorded).

// PipelineFailed — the construction pipeline reached a terminal FAILURE conclusion.

// PipelineCancelled — the construction pipeline run was cancelled.

// PipelineTimedOut — the construction pipeline timed out (or the observe poll
// budget was exhausted without a terminal phase).

// VarianceExhausted — the supervision loop exhausted its variance/retry budget.

// EscalationTimedOut — an escalation waited for an operator override that never
// came within the bounded escalation-wait window.

// ComponentUnresolved — an eligible activity could not be dispatched because its
// authored componentId names no component in the committed systemDesign. A plan
// defect, terminal until a human amends the activity list — deliberately NOT routed
// through the interventionEngine, which adjudicates variance for work legitimately
// in flight. Reserved for the componentId case; a dependency-graph defect on the
// same activity is DependencyUnresolved or DependencyCycle instead.

// DependencyUnresolved — an eligible activity could not be dispatched because one
// of its dependency ids names neither an activity in the committed activity list
// nor a milestone in the committed network. A dangling reference. FailureDetail
// carries the activity and the dangling id. Repair: fix the id, or author the
// missing node. Same terminal/non-intervention treatment as ComponentUnresolved.

// DependencyCycle — an eligible activity could not be dispatched because
// dependency resolution found a cycle through activities/milestones. Every id
// resolves; the topology is wrong. FailureDetail carries the cycle path. Repair:
// break the cycle by removing an edge. Same terminal/non-intervention treatment
// as ComponentUnresolved.

// NoProgress — two consecutive attempts of a task left an identical tree and failed
// identically, so more budget cannot help. The repair is a changed input: a note, a
// send-back, or a fix to the platform. Appended, because stored values are integers.
//
// UpstreamDesignDefect — a state write of the activity was refused by the Method write gate for
// findings that only committed design slots own, so no attempt of this activity can cure it. The
// activity ends at the first such refusal, with no retry. FailureDetail names the slots to amend,
// every rule id and the first finding's message. Repair: amend the named design slot, then
// re-run. Appended, because stored values are integers. Same terminal/non-intervention treatment
// as ComponentUnresolved.
//
// PlatformGap — a test-plan task's admitted plan blocker named a platform gap (reportPlanBlocker,
// SPEC §9): the harness lacks a capability, so neither an attempt nor any design amendment can
// clear the finding. The activity stops at once, no attempt is spent, and the verb has filed a
// platform defect. Repair: the platform supplies the capability, then re-run. Appended, because
// stored values are integers.
//
// ActivityUnclassifiable — an eligible activity could not be dispatched because its
// authored (workerClass, coding) pair matches no ClassifyActivity rule, so no
// ActivityType — and therefore no phase profile and no slash command — can be
// resolved for it. A plan defect: dispatching anyway is what handed an infra activity
// a testing command. FailureDetail carries the activity id, its workerClass and its
// coding flag. Repair: amend workerClass or coding in the committed activity list.
// Same terminal/non-intervention treatment as ComponentUnresolved.

// String returns the canonical wire name for the failure reason.
func (r FailureReason) String() string {
	switch r {
	case PipelineFailed:
		return "pipelineFailed"
	case PipelineCancelled:
		return "pipelineCancelled"
	case PipelineTimedOut:
		return "pipelineTimedOut"
	case VarianceExhausted:
		return "varianceExhausted"
	case EscalationTimedOut:
		return "escalationTimedOut"
	case ComponentUnresolved:
		return "componentUnresolved"
	case DependencyUnresolved:
		return "dependencyUnresolved"
	case DependencyCycle:
		return "dependencyCycle"
	case NoProgress:
		return "noProgress"
	case ActivityUnclassifiable:
		return "activityUnclassifiable"
	case UpstreamDesignDefect:
		return "upstreamDesignDefect"
	case PlatformGap:
		return "platformGap"
	case FailureReasonUnknown:
		return "unknown"
	}
	// Unreachable for the eleven defined FailureReason values above (the exhaustive
	// linter enforces that every real variant has its own case); kept as a
	// defensive fallback for an out-of-range ordinal.
	return "unknown"
}

// PhaseCompletion is one App-A internal phase record within an activity's Phases slice.
// Binary exit (App A §1.1): Completed=true only when the review gate passed. Weight
// is the fraction of activity progress this phase carries (sums to 100 per type).
// ArtifactRef is a pointer into phaseArtifacts/serviceContracts/Produced.
type PhaseCompletion struct {
	Phase       ActivityMethodPhase `json:"phase"`
	Weight      int                 `json:"weight"`
	Label       string              `json:"label,omitempty"`
	Completed   bool                `json:"completed,omitempty"`
	CompletedAt *time.Time          `json:"completedAt,omitempty"`
	ArtifactRef string              `json:"artifactRef,omitempty"`
}

// RecordOrigin says how a TaskAttempt came to exist. It is REQUIRED on every attempt
// and is never omitempty.
//
// The zero value is OriginSynthesized on purpose. A missing or dropped stamp must fail
// SUSPICIOUS, never blessed — an omitempty field whose zero value meant "observed" is
// exactly how a fabricated row would launder itself through a round-trip.
//
// Three values, not two: some rows genuinely can be reconstructed from real evidence
// (a frozen contract in .serviceContracts, a merged commit). Those are not lies and
// must not be tarred as fakes; they were also not observed.
type RecordOrigin string

// The three origins. OriginSynthesized MUST remain the empty string.
const (
	// OriginSynthesized — fabricated for the UI wave; no event backs it. ZERO VALUE.
	OriginSynthesized RecordOrigin = ""
	// OriginBackfilled — reconstructed from real evidence recorded elsewhere.
	OriginBackfilled RecordOrigin = "backfilled"
	// OriginObserved — written by the running system from a real event.
	OriginObserved RecordOrigin = "observed"
)

// AttemptProvenance carries the reason, not just the flag: what produced this record
// and what it was derived from.
//
// This is deliberately NOT the existing Provenance type in projectstateaccess.go — that
// one answers a different question (who approved a design commit). Do not overload it.
type AttemptProvenance struct {
	// Origin is required; the zero value is OriginSynthesized.
	Origin RecordOrigin `json:"origin"`
	// Generator names the producing tool and sha, e.g. "cmd/backfill-attempts@a1b2c3d".
	Generator string `json:"generator,omitempty"`
	// GeneratedAt is when the record was produced (not when the work happened).
	GeneratedAt *time.Time `json:"generatedAt,omitempty"`
	// Basis names what this was derived from, e.g. "serviceContracts[artifactAccess]".
	// Empty for pure fiction; REQUIRED for OriginBackfilled.
	Basis string `json:"basis,omitempty"`
}

// Validate enforces the closed enum and the backfilled-needs-a-basis rule.
func (p AttemptProvenance) Validate() error {
	switch p.Origin {
	case OriginSynthesized, OriginObserved:
	case OriginBackfilled:
		if p.Basis == "" {
			return fmt.Errorf("provenance: origin %q requires a non-empty basis", p.Origin)
		}
	default:
		return fmt.Errorf("provenance: unknown origin %q", p.Origin)
	}
	return nil
}

// originRank orders origins worst-first for the contagion rule.
func originRank(o RecordOrigin) int {
	switch o {
	case OriginSynthesized:
		return 0
	case OriginBackfilled:
		return 1
	case OriginObserved:
		return 2
	default:
		return 0 // unknown is as bad as synthesized
	}
}

// worstOrigin implements the contagion rule: a value derived from any synthesized input
// is itself synthesized. PhaseCompletion.Completed, activity progress and project earned
// value all inherit the worst origin among their inputs.
//
// Without this, rows are honestly badged while the header launders a fabricated
// aggregate — the single worst lie available to this work.
//
// No inputs means nothing was derived from anything unknown: OriginObserved.
func worstOrigin(origins ...RecordOrigin) RecordOrigin {
	worst := OriginObserved
	for _, o := range origins {
		if originRank(o) < originRank(worst) {
			worst = o
		}
	}
	return worst
}

// TaskOutcome is the terminal state of one attempt at a Figure A-1 task.
type TaskOutcome string

// The five task outcomes. OutcomePending is the zero value: an attempt that has been
// started and has not yet resolved.
const (
	OutcomePending  TaskOutcome = ""
	OutcomePassed   TaskOutcome = "passed"
	OutcomeRejected TaskOutcome = "rejected"
	OutcomeFailed   TaskOutcome = "failed"
	OutcomeSkipped  TaskOutcome = "skipped"
)

// TaskActor is who performed an attempt.
type TaskActor string

// The three actors.
const (
	ActorAgent  TaskActor = "agent"
	ActorHuman  TaskActor = "human"
	ActorSystem TaskActor = "system"
)

// EvidenceKind discriminates what an attempt's evidence points at. It is also the UI's
// click dispatch: an episode opens the agentic episode detail, an artifact or contract
// opens the thing under review. No second lookup table.
type EvidenceKind string

// The evidence kinds.
const (
	EvidenceNone     EvidenceKind = ""
	EvidenceEpisode  EvidenceKind = "episode"
	EvidenceArtifact EvidenceKind = "artifact"
	EvidenceContract EvidenceKind = "contract"
	EvidenceGit      EvidenceKind = "git"
	// EvidenceCheckRun cites a recorded CheckRun by its id (.testingState.checkRuns[].id). It
	// is the ONLY evidence a `testing` pass of a test-planned activity may carry (see
	// QualifiedAttempts): the testing gate writes it when the integration run it judged
	// qualified.
	EvidenceCheckRun EvidenceKind = "checkRun"
)

// THE TESTING TASK PASSES ONLY ON A QUALIFYING TEST RUN (spec 2026-10-02 §1 T4, §6.5).
//
// A lifecycle that binds a test plan — the service and frontend lifecycles, whose phase set
// carries MethodPhaseTestPlan — exits its Integration phase through the `testing` review, and
// T4 says that review passes only on a full green integration CheckRun at the judged revision that
// renders. The testing gate (the delivery Manager's DeliveryActivityWorkflow) checks all four
// §6.5 rules before it passes, and records the run it judged as the pass's evidence
// (EvidenceCheckRun). So a `testing` pass that cites no run is a pass nobody judged against a
// run — the backfill's "assume it is done" rows, a human override of a held gate, a record
// written before the gate existed — and it does not stand:
//
//   - every READ resolves it as not passed (QualifiedAttempts, which ResolvePhaseCompletions
//     and the delivery Manager's views and walk seed read through), so the activity's
//     Integration phase stays open and its testing task reads pending review;
//   - the WRITE refuses it (RecordAttemptOutcome), so the store never records a new one.
//
// The test is the citation, not a lookup of the run: the run is published on the activity
// branch by the venue and reaches main only with the activity's merge, so the row on main
// cannot be required to sit beside it. The gate that wrote the citation is what checked it.

// testsScenarios reports whether a lifecycle profile binds a test plan, and so whether its
// `testing` review judges a scenario run (T4).
func testsScenarios(pr Profile) bool {
	return slices.ContainsFunc(pr.Phases, func(p ProfilePhase) bool { return p.Phase == MethodPhaseTestPlan })
}

// testingPassCitesRun reports whether a passed `testing` attempt carries the evidence T4
// requires: a cited CheckRun id.
func testingPassCitesRun(a TaskAttempt) bool {
	return a.Evidence.Kind == EvidenceCheckRun && a.Evidence.Ref != ""
}

// QualifiedAttempts is the attempt ledger as every reader must resolve it: when scenarioTested
// (the activity's lifecycle binds a test plan), each `testing` attempt that PASSED without
// citing a CheckRun is dropped, so the testing task reads as undecided rather than passed. Every
// other attempt, and every attempt of a lifecycle that binds no test plan, is kept as it is.
// The input is never modified.
func QualifiedAttempts(scenarioTested bool, attempts []TaskAttempt) []TaskAttempt {
	if !scenarioTested {
		return attempts
	}
	return slices.DeleteFunc(slices.Clone(attempts), func(a TaskAttempt) bool {
		return a.Task == TaskTesting && a.Outcome == OutcomePassed && !testingPassCitesRun(a)
	})
}

// EvidenceRef points an attempt at what it produced or reviewed.
type EvidenceRef struct {
	Kind EvidenceKind `json:"kind,omitempty"`
	Ref  string       `json:"ref,omitempty"`
}

// TaskAttempt is one execution of one Figure A-1 task. Attempts form an APPEND-ONLY
// ledger on ActivityExecution.
//
// Append-only, not a task-with-attempts-array, for three reasons: the tasks that did
// NOT happen must still render, and their row set comes from TasksForProfile rather
// than from storage (a stored skeleton would duplicate ProfileFor in the data and let
// the two drift — that has already happened once and been cleaned up); appending an
// identified record converges safely under Temporal retry where a nested array mutation
// is a read-modify-write; and ArtifactSlot.reviewThread is existing precedent for a
// round-numbered append-only ledger.
//
// Löwy's retry rule ("a failing review causes the developer to repeat the preceding
// internal task") renders directly from this: detailedDesign#1 passed →
// designReview#1 rejected → detailedDesign#2 passed → designReview#2 passed.
type TaskAttempt struct {
	// AttemptID is "<activityId>:<task>:<n>" — always produced by AttemptID().
	AttemptID string `json:"attemptId"`
	// Task is one of the twelve Figure A-1 tasks.
	Task MethodTask `json:"task"`
	// Phase is denormalized from PhaseForTask(Task) for query convenience.
	Phase ActivityMethodPhase `json:"phase"`
	// Attempt is 1-based, per (activity, task).
	Attempt int `json:"attempt"`
	// Actor is who performed this attempt.
	Actor TaskActor `json:"actor,omitempty"`
	// StartedAt is when the attempt began.
	StartedAt *time.Time `json:"startedAt,omitempty"`
	// EndedAt is when it resolved; nil while Outcome is OutcomePending.
	EndedAt *time.Time `json:"endedAt,omitempty"`
	// Outcome is the terminal state; the zero value is OutcomePending.
	Outcome TaskOutcome `json:"outcome,omitempty"`
	// Evidence points at what this attempt produced or reviewed.
	Evidence EvidenceRef `json:"evidence"`
	// Detail is the attempt's own render-ready sentence, verbatim, and EMPTY where the
	// attempt had nothing to say beyond its outcome. It is durable because it is the only
	// place a reader can learn WHAT an attempt did rather than merely that it passed: the
	// Project-Design compute records here which planning-assumption families it had to
	// default, and the M0 review is a SPEND APPROVAL over exactly those numbers. Before
	// stage 4b2 the strategy produced this sentence (deliveryactivity.go's sdpComputeStrategy)
	// and nothing persisted it, so the founder approved a cost computed on assumptions no
	// view could show them.
	Detail string `json:"detail,omitempty"`
	// Provenance is REQUIRED and never omitempty — see AttemptProvenance.
	Provenance AttemptProvenance `json:"provenance"`
	// Cause is why the attempt failed, when it did: the cause the agentic job reported, the gate's
	// truth from the recorded check run, or noProgress. Nil on a passing attempt and on every
	// attempt recorded before causes were typed. The bench classifies failed runs by its kind.
	Cause *FailureCause `json:"cause,omitempty"`
	// BaseSHA is the base the attempt's work was measured from: the activity branch tip when the
	// task's first attempt began. Empty where no venue reported one (the cloud arm, and every
	// attempt recorded before the base was kept). It is what a resumed walk reseeds the task's base
	// from, so a redispatch after a restart measures net work from the same commit.
	BaseSHA string `json:"baseSha,omitempty"`
}

// taskAttemptFields is TaskAttempt without its sum-typed member's codec.
type taskAttemptFields TaskAttempt

// taskAttemptWire is TaskAttempt's wire form: the cause is the sum's {"kind","model"} envelope.
type taskAttemptWire struct {
	taskAttemptFields
	Cause json.RawMessage `json:"cause,omitempty"`
}

// MarshalJSON writes the attempt with its cause as the sum's envelope.
func (a TaskAttempt) MarshalJSON() ([]byte, error) {
	w := taskAttemptWire{taskAttemptFields: taskAttemptFields(a)}
	w.taskAttemptFields.Cause = nil
	if a.Cause != nil && *a.Cause != nil {
		raw, err := MarshalFailureCause(*a.Cause)
		if err != nil {
			return nil, err
		}
		w.Cause = raw
	}
	return json.Marshal(w)
}

// UnmarshalJSON strictly decodes an attempt: a field it does not declare is refused, and its cause
// must be one of the sum's kinds.
func (a *TaskAttempt) UnmarshalJSON(raw []byte) error {
	var w taskAttemptWire
	if err := decodeStrictJSON(raw, &w); err != nil {
		return err
	}
	*a = TaskAttempt(w.taskAttemptFields)
	a.Cause = nil
	if len(w.Cause) > 0 {
		cause, err := decodeSum(w.Cause, "attempt cause", newFailureCauseForKind)
		if err != nil {
			return err
		}
		a.Cause = &cause
	}
	return nil
}

// taskAttemptInputFields is TaskAttemptInput without its sum-typed member's codec.
type taskAttemptInputFields TaskAttemptInput

// taskAttemptInputWire is TaskAttemptInput's wire form: the cause is the sum's envelope.
type taskAttemptInputWire struct {
	taskAttemptInputFields
	Cause json.RawMessage `json:"cause,omitempty"`
}

// MarshalJSON writes the input with its cause as the sum's envelope.
func (a TaskAttemptInput) MarshalJSON() ([]byte, error) {
	w := taskAttemptInputWire{taskAttemptInputFields: taskAttemptInputFields(a)}
	w.taskAttemptInputFields.Cause = nil
	if a.Cause != nil && *a.Cause != nil {
		raw, err := MarshalFailureCause(*a.Cause)
		if err != nil {
			return nil, err
		}
		w.Cause = raw
	}
	return json.Marshal(w)
}

// UnmarshalJSON decodes an input; its cause, when present, must be one of the sum's kinds.
func (a *TaskAttemptInput) UnmarshalJSON(raw []byte) error {
	var w taskAttemptInputWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return err
	}
	*a = TaskAttemptInput(w.taskAttemptInputFields)
	a.Cause = nil
	if len(w.Cause) > 0 && string(w.Cause) != "null" {
		cause, err := decodeSum(w.Cause, "attempt cause", newFailureCauseForKind)
		if err != nil {
			return err
		}
		a.Cause = &cause
	}
	return nil
}

// latestAttempt returns the highest-numbered attempt at a task.
func latestAttempt(attempts []TaskAttempt, t MethodTask) (TaskAttempt, bool) {
	var best TaskAttempt
	found := false
	for _, a := range attempts {
		if a.Task != t {
			continue
		}
		if !found || a.Attempt > best.Attempt {
			best, found = a, true
		}
	}
	return best, found
}

// phaseCompleteFromAttempts implements App A's binary exit criterion verbatim: a phase
// is complete iff its GATE task's LATEST attempt passed.
//
// This is why PhaseCompletion.Completed becomes derived rather than written, and why a
// passed non-gate task earns no fractional credit — "the Construction phase is complete
// once you have had the code review, not simply when the code is checked in."
//
// TWO return values, not one. "The gate was rejected" and "there is no gate attempt at
// all" are different facts, and a single bool conflates them into "not complete". The
// read path must let a stored completion stand where the ledger is SILENT (silence is
// not a denial — the partial ledgers the backfill produces mention four tasks out of
// twelve) and must overrule it where the ledger has decided. A one-bool version of this
// function is unusable for exactly that reason, which is how the repo came to carry the
// correct logic inline and unnamed beside a dead exported helper named after App A's
// criterion that got the distinction wrong.
//
// decided is false when the phase has no gate task at all, or when its gate task has no
// attempt; complete is meaningless unless decided is true.
func phaseCompleteFromAttempts(attempts []TaskAttempt, p ActivityMethodPhase) (complete, decided bool) {
	gate := GateTaskFor(p)
	if gate == "" {
		return false, false
	}
	latest, ok := latestAttempt(attempts, gate)
	if !ok {
		return false, false
	}
	return latest.Outcome == OutcomePassed, true
}

// AttemptsWorstOrigin is the contagion roll-up for one activity's ledger.
//
// MEANINGFUL ONLY OVER A NON-EMPTY LEDGER. An empty ledger seeds to OriginObserved,
// which is correct as an aggregate — nothing was derived from anything unknown — and a
// trap at row level: read alone, it renders "recorded" for a row about which nothing is
// known. It must NOT be changed to OriginSynthesized (that would tar the 44 empty-ledger
// rows as fabricated when the truth is that nothing was derived at all); the consumer
// suppresses the stamp instead when the ledger is empty. See the SPA's mapConstructionRow.
func AttemptsWorstOrigin(attempts []TaskAttempt) RecordOrigin {
	origins := make([]RecordOrigin, 0, len(attempts))
	for _, a := range attempts {
		origins = append(origins, a.Provenance.Origin)
	}
	return worstOrigin(origins...)
}

// ActivityExecution is the per-activity execution record: two APPEND-ONLY ledgers and
// the sticky head facts. Everything else about an activity — its lifecycle-phase
// completions, its coarse build status, its coarse lifecycle phase, its earned value —
// is DERIVED from these on read (spec §5.3). A derived field that is also stored is two
// answers to one question, and this type deliberately holds only one of each.
//
// It replaces ActivityExecution, and its map member replaces
// `.activityConstruction` with `.activityExecution` — the wave's ONE sanctioned wire
// break. The five members it no longer holds (phase, phases, currentPhase, kind,
// buildStatus) are still READ off legacy documents through
// LegacyActivityConstructionRow, which decodeProjectDoc and ProjectEnvelope.Decode
// accept until `cmd/migrate-activity-execution` (task 9) rewrites this repo's own state;
// the legacy member is deleted outright in stage 6.
//
// One per network activity, keyed by ActivityID in Project.ActivityExecution. Additive,
// populated only in Phase 3.
type ActivityExecution struct {
	// ActivityID is the network activity id — the map key (NAME-as-identity).
	ActivityID string `json:"activityID"`
	// Type is the canonical activity-type axis (§2.1 design).
	Type ActivityType `json:"type,omitempty"`
	// Variant discriminates testing sub-types (only set when Type==ActivityTypeTesting).
	Variant TestingVariant `json:"variant,omitempty"`
	// Pin is the lifecycle this activity's task DAG was resolved against when it opened.
	// A POINTER so a row opened before pinning existed stays byte-identical; nil means
	// the row predates the pin and its DAG shape is whatever the current method-assets
	// release says, which is exactly the ambiguity the pin removes going forward.
	Pin *LifecyclePin `json:"lifecyclePin,omitempty"`
	// PinHistory records every pin this row has been re-pinned AWAY from, oldest first,
	// each with the time it was superseded. The pin is write-once while the row is LIVE
	// and re-pinnable once per requeue re-arm; this is what keeps the ledger honest across
	// that: an attempt written before a SupersededAt was written under that entry's Pin.
	// Appended in the same transition as the re-pin; empty for a row never re-pinned.
	PinHistory []LifecyclePinSuperseded `json:"lifecyclePinHistory,omitempty"`
	// StartedAt is the server-resolved timestamp when the activity was opened.
	StartedAt *time.Time `json:"startedAt,omitempty"`
	// CompletedAt is the server-resolved timestamp of the activity's binary exit. It is
	// WRITE-ONCE and, with FailureReason, is the whole of the row's terminality: the
	// coarse Done/Failed roll-up no reader stores any more is derived from these two.
	CompletedAt *time.Time `json:"completedAt,omitempty"`
	// FailureReason is the closed-enum cause of a terminal failure (cancelled/failed/
	// timed-out pipeline, exhausted variance budget, escalation timeout). Zero
	// (FailureReasonUnknown) means the activity did not fail. STORED, not derived: a
	// failure is a fact about the run, not a roll-up of the ledgers, and it is what makes
	// the terminal sticky.
	FailureReason FailureReason `json:"failureReason,omitempty"`
	// FailureDetail is the human-readable diagnostic captured alongside FailureReason
	// (the pipeline's neutral diagnostic / a short escalation note). Empty otherwise.
	FailureDetail string `json:"failureDetail,omitempty"`
	// TailFailureDetail is set when an activity's MERGE TAIL failed AFTER its binary exit
	// was recorded — it completed its work and failed to land it.
	//
	// It is a THIRD HEAD FACT and NOT a re-meaning of FailureDetail, whose pair with
	// FailureReason every reader and every write site assumes: a Completed row carrying a
	// FailureReason is a contradiction, and a Completed row carrying a tail failure is an
	// honest and different thing. Routing a tail failure through failWalk instead would
	// write VarianceExhausted over an already-recorded Completed, which is a decision about
	// the documented heal-by-re-open path rather than a line to add.
	//
	// WRITE-ONCE, and cleared only by a requeue note — which clears the other four head
	// facts with it, so the heal cannot leave half a terminal behind. The operator's red
	// node is DERIVED from it (ActivityConstructionCompletedNotLanded), never stored:
	// derived-not-stored is the spec's own rule for anything a ledger can answer.
	//
	// STAGE 4b3 TASK 8 ADDED THE MEMBER; TASK 9 IS THE WRITER AND THE DERIVER. The member
	// landed a task early because one wave gets one model edit — and because, measured, this
	// struct is hand-written rather than generated (the contract binds it through x-go-type,
	// not a $def), so it could not have ridden that edit at all.
	//
	// EXACTLY ONE WRITER: RecordActivityOutcome's broken-tail arm, reached from the child's
	// recordTailFailure. Exactly one clearer: reopenTerminalRow. A third site touching this
	// field is a defect — the whole reason it is a separate fact is that nobody may re-label
	// a terminal somebody else established.
	TailFailureDetail string `json:"tailFailureDetail,omitempty"`
	// Attempts is the APPEND-ONLY Figure A-1 task ledger — the record of what happened.
	// Every lifecycle-phase completion is derived from it (phaseCompleteFromAttempts).
	Attempts []TaskAttempt `json:"attempts,omitempty"`
	// Reviews is the APPEND-ONLY review-round ledger (activityExecutionAccess, stage 3):
	// what was judged, by whom, with which verdicts and which thread, and how the round
	// was decided. It is the record a send-back used to leave only as a one-line
	// OperatorNote — no roster, no verdicts, no subject, no round number. omitempty keeps
	// a row without rounds byte-identical to one written before rounds existed.
	Reviews []ReviewRound `json:"reviews,omitempty"`
	// OperatorNotes is the APPEND-ONLY list of notes an operator recorded against this
	// activity (RecordOperatorNote), in recorded order. NARROWED in stage 3: the new
	// verbs no longer WRITE a NoteSendBack — a send-back is a ReviewRound now, and a note
	// is the delivery vehicle for the feedback the NEXT dispatch must carry. The retired
	// facet's writer keeps recording them until stage 4 so the two rails agree meanwhile.
	OperatorNotes []OperatorNote `json:"operatorNotes,omitempty"`
	// Version is the PER-ACTIVITY optimistic counter, stamped by every transition on this
	// row — BOTH rails' (upsertActivityExecution for the retired facet's verbs and the
	// births, withActivityVersion for the narrow ones), because a counter only one rail
	// advanced would stand still across a real write and tell a reader nothing happened. The project-level Version is the git-CAS token for the whole document; this one
	// is scoped to the row, so two children writing DIFFERENT activities never contend and
	// two writers on the SAME activity cannot interleave. NOT omitempty: a row whose
	// version is absent and a row at version 0 are the same row, and a counter that
	// disappears at its starting value is a counter a reader cannot trust.
	Version int64 `json:"version"`
}

// LegacyActivityConstructionRow is the PRE-STAGE-3 shape of a stored row, read (never
// written) so that a project.json committed before the rename keeps every fact it holds
// until `cmd/migrate-activity-execution` (task 9) rewrites it. decodeProjectDoc and
// ProjectEnvelope.Decode fall back to it when the new member is absent.
//
// It is the ONE place the five derived members still have a typed reader: the migration
// tool needs them (a stored phase completion is the only evidence a pre-ledger row holds
// about how far it got), and every other reader now derives the same facts from the
// ledgers. Deleted in stage 6 with the legacy member itself.
type LegacyActivityConstructionRow struct {
	ActivityID    string              `json:"activityID"`
	Type          ActivityType        `json:"type,omitempty"`
	Variant       TestingVariant      `json:"variant,omitempty"`
	Phase         LegacyCoarsePhase   `json:"phase"`
	Phases        []PhaseCompletion   `json:"phases,omitempty"`
	Attempts      []TaskAttempt       `json:"attempts,omitempty"`
	CurrentPhase  ActivityMethodPhase `json:"currentPhase,omitempty"`
	StartedAt     *time.Time          `json:"startedAt,omitempty"`
	CompletedAt   *time.Time          `json:"completedAt,omitempty"`
	Kind          ActivityType        `json:"kind,omitempty"`
	BuildStatus   ActivityBuildStatus `json:"buildStatus,omitempty"`
	FailureReason FailureReason       `json:"failureReason,omitempty"`
	FailureDetail string              `json:"failureDetail,omitempty"`
	OperatorNotes []OperatorNote      `json:"operatorNotes,omitempty"`
	Reviews       []ReviewRound       `json:"reviews,omitempty"`
	Pin           *LifecyclePin       `json:"lifecyclePin,omitempty"`
	Version       int64               `json:"version,omitempty"`
}

// LegacyCoarsePhase is the legacy row's stored coarse roll-up, kept as its own named type
// so nothing can read it as the live ActivityConstructionPhase the read path derives. Its
// ordinals are ActivityConstructionPhase's, unchanged — wire-visible ordinals are never
// renumbered.
type LegacyCoarsePhase int

// The legacy coarse roll-up's stored ordinals.
const (
	LegacyPhaseNotStarted LegacyCoarsePhase = 0
	LegacyPhaseRunning    LegacyCoarsePhase = 1
	LegacyPhaseDone       LegacyCoarsePhase = 2
	LegacyPhaseFailed     LegacyCoarsePhase = 3
)

// toActivityExecution carries a legacy row forward. The five derived members are DROPPED,
// which is the point of the wave — except for the one fact they hold that the head facts
// otherwise lose: a legacy row whose coarse roll-up says it exited carries no exit
// timestamp of its own on the documents written before CompletedAt was stamped, so its
// terminality is preserved through FailureReason (for a stored Failed) and through
// CompletedAt (for a stored Done). Without that, every already-finished activity in a
// pre-rename document would read as never started the moment this decoder ran, and the
// pump would re-dispatch it.
//
// The exit stamp such a row gets is its own StartedAt, or the ZERO time when it carries
// neither — "it exited, at a time nobody recorded". That is representable and honest,
// where nil is not: nil means "still running", which is the one thing the row is not.
// The migration replaces it with the ledger's own clock.
//
// INTEGRATION IS THE SECOND FACT THE HEAD FACTS CANNOT HOLD. An exit stamp says the
// activity finished; it does not say every gate passed, and CoarseBuildStatusFor reads a
// finished row with no ledger as in-review. A legacy row that stored BuildStatus ==
// Integrated was ASSERTING that every gate passed, and two consumers act on it —
// isConstructionComplete (the catalog's Operating signal) and computeEVAtRead's integrated
// set. Dropping it would quietly un-complete a finished dogfood project. So the claim is
// carried forward as the EVIDENCE the derivation reads: the stored phase completions
// materialized into passed gate attempts, stamped backfilled with the basis naming where
// they came from, because that is the ledger's own vocabulary for "reconstructed from real
// evidence recorded elsewhere" and a live reader must never mistake them for observed ones.
// A stored Integrated with no phase set falls back to the row's profile, which is what
// Integrated means: all of it.
func (r LegacyActivityConstructionRow) toActivityExecution() ActivityExecution {
	out := ActivityExecution{
		ActivityID:    r.ActivityID,
		Type:          r.Type,
		Variant:       r.Variant,
		Pin:           r.Pin,
		StartedAt:     r.StartedAt,
		CompletedAt:   r.CompletedAt,
		FailureReason: r.FailureReason,
		FailureDetail: r.FailureDetail,
		Attempts:      r.Attempts,
		Reviews:       r.Reviews,
		OperatorNotes: r.OperatorNotes,
		Version:       r.Version,
	}
	if r.Phase == LegacyPhaseFailed && out.FailureReason == FailureReasonUnknown {
		out.FailureReason = PipelineFailed
	}
	if (r.Phase == LegacyPhaseDone || r.Phase == LegacyPhaseFailed) && out.CompletedAt == nil {
		exited := time.Time{}
		if r.StartedAt != nil {
			exited = *r.StartedAt
		}
		out.CompletedAt = &exited
	}
	if r.BuildStatus == BuildIntegrated {
		out.Attempts = append(out.Attempts, r.integratedGateAttempts(out.Attempts)...)
	}
	return out
}

// integratedGateAttempts materializes the gate attempts a legacy BuildStatus == Integrated
// row is asserting, for every lifecycle phase its ledger has not already decided. The
// phase set is the row's stored one where it has it and its profile otherwise — a stored
// Integrated claims the whole lifecycle, not the part that happened to be written down.
//
// Attempt numbers start ABOVE anything the ledger holds for that gate, so a reconstructed
// attempt can never collide with or displace a recorded one, and a gate the ledger has
// already decided is skipped entirely: a recorded rejection outranks a stored roll-up.
func (r LegacyActivityConstructionRow) integratedGateAttempts(held []TaskAttempt) []TaskAttempt {
	phases := r.Phases
	if len(phases) == 0 {
		phases = ProfileFor(r.Type, r.Variant).toPhaseCompletions()
	}
	var out []TaskAttempt
	for _, pc := range phases {
		gate := GateTaskFor(pc.Phase)
		if gate == "" {
			continue
		}
		if _, decided := latestAttempt(held, gate); decided {
			continue
		}
		n := 1
		for _, a := range held {
			if a.Task == gate && a.Attempt >= n {
				n = a.Attempt + 1
			}
		}
		minted := TaskAttempt{
			AttemptID: AttemptID(r.ActivityID, gate, n),
			Task:      gate,
			Phase:     pc.Phase,
			Attempt:   n,
			// The agent, matching applyPhaseCompletion and cmd/backfill-attempts: the three
			// synthesizers must agree, or the same reconstructed gate would read as done by
			// somebody different depending on which one minted it.
			Actor:   ActorAgent,
			EndedAt: pc.CompletedAt,
			Outcome: OutcomePassed,
			Provenance: AttemptProvenance{
				Origin: OriginBackfilled,
				Basis:  "legacy activityConstruction.phases",
			},
		}
		// Accumulated, not just appended: two phases of one profile could name the SAME
		// gate task, and numbering each against the ORIGINAL ledger alone would mint the
		// same AttemptID twice — and an AttemptID is the episode ledger's join key.
		held = append(held, minted)
		out = append(out, minted)
	}
	return out
}

// activityExecutionOrLegacy is the read-both half of stage 3's wire break: the new member
// wherever the document carries one, the carried-forward legacy member otherwise. Named
// once so the on-disk codec and the Temporal envelope cannot answer it two ways.
func activityExecutionOrLegacy(rows map[string]ActivityExecution, legacy map[string]LegacyActivityConstructionRow) map[string]ActivityExecution {
	if rows != nil {
		return rows
	}
	if len(legacy) == 0 {
		return nil
	}
	out := make(map[string]ActivityExecution, len(legacy))
	for id, r := range legacy {
		out[id] = r.toActivityExecution()
	}
	return out
}

// OperatorNote is one note an operator recorded against an activity (plan B1.1): a
// phase gate's SendBack feedback, or the reason given for an override. It is an ACTIVITY
// fact, not an attempt one: it is written at a gate occurrence or an escalation and
// delivered to the NEXT agent attempt, which does not exist yet when the note is
// recorded. The delivery stamp names that attempt by its AttemptID — the same key its
// episode carries as TargetRef — so the ledger join survives.
type OperatorNote struct {
	// NoteID is the caller's deterministic id; one id names one note.
	NoteID string `json:"noteId"`
	// Kind is why the note was written (the closed OperatorNoteKind vocabulary).
	Kind OperatorNoteKind `json:"kind"`
	// Gate is the gate it was written at: a lifecycle phase's wire name, "merge" or
	// "takeover"; empty when none applies.
	Gate string `json:"gate,omitempty"`
	// Text is the operator's note, verbatim.
	Text string `json:"text"`
	// Comments are the anchored comments that rode with the note.
	Comments []NoteComment `json:"comments,omitempty"`
	// RecordedAt is the server clock when RecordOperatorNote committed.
	RecordedAt time.Time `json:"recordedAt"`
	// DeliveredToAttemptID is the AttemptID of the agent dispatch that carried the note;
	// empty while it is pending.
	DeliveredToAttemptID string `json:"deliveredToAttemptId,omitempty"`
	// DeliveredAt is the server clock when that delivery was recorded; nil while pending.
	DeliveredAt *time.Time `json:"deliveredAt,omitempty"`
}

// PendingOperatorNotes returns the notes on r that an agent dispatch still owes, in
// recorded order: undelivered, of a kind that is delivered at all. A skip note never
// is — nothing runs after a skip. The construction Manager seeds a run's pending notes
// from it (the notes a re-queue or an earlier run left undelivered) and uses it as the
// one rule for which recorded kinds ride the next agent dispatch (plan B1.4).
//
// NoteSendBack IS STILL AMONG THEM, and stage 3 deliberately did not take it out.
//
// The WRITER stopped: behind changeExecutionLedger a send-back is a ReviewRound — roster,
// verdict, comments, round number, subject — and its feedback rides the redraft
// workflow-locally, so no new NoteSendBack is ever recorded (spec §5.3: pending feedback
// is the latest round's OPEN comments). Narrowing the READER in the same wave was tried
// and reverted, for a reason the replay fixtures stated plainly: a pre-fence execution
// still in flight records a NoteSendBack and delivers it THROUGH THIS RULE, so dropping
// the kind here deletes a Temporal command from a history that already recorded it
// (post-b1/gate-sendback-redraft-approve fails on exactly that). It would also silently
// strand a real, undelivered steer that an earlier run left on a row no round covers.
//
// It narrows in stage 6, with the fixtures that record the delivery and the last writer
// of the kind. Until then: written by one rail, read by both. The other five kinds are
// untouched either way — OperatorNotes is narrowed, not deleted.
func PendingOperatorNotes(r ActivityExecution) []OperatorNote {
	var out []OperatorNote
	for _, n := range r.OperatorNotes {
		if n.DeliveredToAttemptID != "" {
			continue
		}
		switch n.Kind {
		case NoteSendBack, NoteRetry, NoteTakeover, NoteReassign, NoteRequeue:
			out = append(out, n)
		case NoteSkip, OperatorNoteKindUnknown:
			// never delivered: nothing runs after a skip, and an unknown kind is never recorded.
		}
	}
	return out
}

// CoarsePhaseFor is the HEAD-FACT-aware compute-at-read entry point for the coarse
// lifecycle roll-up nothing stores any more (spec §5.3).
//
// It reads the row's three head facts in strict precedence, and only then the resolved
// phase set:
//   - a recorded FailureReason is STICKY and short-circuits. It is the whole of what
//     "this activity failed" means now, so a late phase completion cannot resurrect a
//     failed activity even in principle — the guard applyPhaseCompletion used to carry
//     against the stored roll-up has nothing left to guard.
//   - a CompletedAt says the activity took its binary exit. Done regardless of how far
//     the ledger got: the Skipped/TakenOver shape exits without every gate passing, and
//     it still unblocks its dependents, exactly as the stored Done used to.
//   - otherwise the ledger decides (CoarsePhase), and a row that has been opened but has
//     no decided phase yet is Running rather than NotStarted — StartedAt is the record
//     that a pump took it.
func CoarsePhaseFor(r ActivityExecution, phases []PhaseCompletion) ActivityConstructionPhase {
	if r.FailureReason != FailureReasonUnknown {
		return ActivityConstructionFailed
	}
	// COMPLETED ITS WORK AND FAILED TO LAND IT (stage 4b3 Task 9). Checked BEFORE Done,
	// because the row genuinely holds a completion and the honest reading is neither Running
	// nor Failed. It is DERIVED from the third head fact rather than stored, so nothing can
	// drift out of step with it — and because it is not Done, AllDepsSatisfied keeps the
	// activity's dependents blocked, which is what stops "the node is red but the plan
	// advanced".
	if r.CompletedAt != nil && r.TailFailureDetail != "" {
		return ActivityConstructionCompletedNotLanded
	}
	if r.CompletedAt != nil {
		return ActivityConstructionDone
	}
	// A ROW THE PUMP OPENED IS DONE ONLY ON ITS EXIT (FIX-037). The ledger resolves Done the
	// instant every gate task has a passed attempt, which is BEFORE the merge tail runs; on a
	// pump-opened row that reading is "every gate passed", not "the work landed".
	// U-SPA-todo-web-app read Done here while its workflow was continuing-as-new into the
	// merge, the bench tore down on it, and the merge never ran. This is the discriminator
	// ResolveDependencySatisfied asks (wedge #6), moved into the one coarse rule so every
	// reader agrees. A backfilled row (no StartedAt) keeps the ledger's Done (ruling Q2).
	if coarse := CoarsePhase(phases); coarse != ActivityConstructionNotStarted {
		if coarse == ActivityConstructionDone && PumpWroteRow(r) {
			return ActivityConstructionRunning
		}
		return coarse
	}
	if r.StartedAt != nil {
		return ActivityConstructionRunning
	}
	return ActivityConstructionNotStarted
}

// CoarseBuildStatusFor is CoarsePhaseFor's shape for the finer build-status lens: a
// recorded FailureReason is the sticky terminal, and otherwise the resolved phase set
// decides — EXCEPT that an activity which took its exit without every gate passing is
// in-review, not in-construction. That is the Skipped/TakenOver shape, which used to be
// a stored BuildInReview and is now derived from the same two facts that produced it.
func CoarseBuildStatusFor(r ActivityExecution, phases []PhaseCompletion) ActivityBuildStatus {
	if r.FailureReason != FailureReasonUnknown {
		return BuildFailed
	}
	// A BROKEN TAIL IS BuildFailed, AND THIS ARM IS LOAD-BEARING (stage 4b3 Task 9). Every
	// gate of a walk whose tail broke DID pass, so without it CoarseBuildStatus(phases) below
	// answers BuildIntegrated — a green "Integrated" chip beside the red node, on an activity
	// whose work never landed. It is asked off the same third head fact CoarsePhaseFor reads,
	// so the chip and the node can never disagree.
	if r.CompletedAt != nil && r.TailFailureDetail != "" {
		return BuildFailed
	}
	status := CoarseBuildStatus(phases)
	if r.CompletedAt != nil && status != BuildIntegrated {
		return BuildInReview
	}
	return status
}

// CoarsePhase derives the coarse ActivityConstructionPhase from the Phases slice
// (compute-at-read; kept for back-compat). Empty/nil phases → NotStarted.
// A stored terminal-failure phase is preserved by callers via CoarsePhaseFor /
// the applyPhaseCompletion guard, NOT here (this derives purely from Phases).
func CoarsePhase(phases []PhaseCompletion) ActivityConstructionPhase {
	if len(phases) == 0 {
		return ActivityConstructionNotStarted
	}
	allDone := true
	anyDone := false
	for _, p := range phases {
		if p.Completed {
			anyDone = true
		} else {
			allDone = false
		}
	}
	if allDone {
		return ActivityConstructionDone
	}
	if anyDone {
		return ActivityConstructionRunning
	}
	return ActivityConstructionNotStarted
}

// CoarseBuildStatus derives the ActivityBuildStatus from the phase set (compute-at-read).
//
// Rules: EVERY phase in the supplied slice complete → BuildIntegrated; the Construction
// phase complete but not all → BuildInReview; otherwise → BuildInConstruction.
//
// The rule is over the SLICE IT IS GIVEN, not over the activity's profile — this
// function never sees the activity's type and cannot look its profile up. It is the
// CALLER's job to pass the profile-derived phase set (the read path does exactly that:
// see ResolvePhaseCompletions, where the profile supplies the row set and the LEDGER
// supplies the state). Handed any other slice, this returns an answer about that slice.
//
// The all-phases rule is deliberate. The old rule returned Integrated on Integration-done
// alone, which is how G-SPA came to report Integrated at 85% with Requirements never
// completed. Requiring every phase makes that state impossible rather than merely
// unlikely — and it works for the profiles that carry no Integration phase at all
// (uiDesign, and the QA-process testing variant), which the old rule left permanently
// stuck in construction. Documentation is NOT one of them: its profile ends in
// {MethodPhaseIntegration, 20, "Doc Review"}.
//
// An EMPTY slice returns BuildInConstruction — a named, plausible value derived from no
// evidence at all. Callers must not reach here with an empty slice for a row they intend
// to render a status chip for; the read path suppresses the whole claim instead (see
// the view row's Classified, and HasBuildEvidence on the wire: a row with no ledger
// resolves to no completions, and its coarse status is marked meaningless rather than
// shown). CoarseBuildStatusFor is the entry point that reads the row's head facts first.
func CoarseBuildStatus(phases []PhaseCompletion) ActivityBuildStatus {
	if len(phases) == 0 {
		return BuildInConstruction
	}
	allDone := true
	constructionDone := false
	for _, p := range phases {
		if !p.Completed {
			allDone = false
		}
		if p.Phase == MethodPhaseConstruction && p.Completed {
			constructionDone = true
		}
	}
	if allDone {
		return BuildIntegrated
	}
	if constructionDone {
		return BuildInReview
	}
	return BuildInConstruction
}

// ActivityType is the canonical persisted activity-type axis (what kind of thing
// is built). Replaces the 3-value ActivityKind; used to derive the phase set a
// C-* activity walks (v3 design §1 tables). SEEDED by the bootstrap generator.
// Existing project.json Kind values 0/1/2 decode verbatim (Service/Frontend/Testing);
// 3/4 (Deployment/Documentation) are additive with no data migration needed.

// ActivityTypeService — a Manager/Engine/ResourceAccess/Client component build.

// ActivityTypeFrontend — a SPA / web UI surface build.

// ActivityTypeTesting — a system-test / CI activity (variant selected by TestingVariant).

// ActivityTypeDeployment — a devops / provisioning activity (R-* prefix, coding=false).

// ActivityTypeDocumentation — a tech-writing / ADR / runbook activity (N-ADR etc.).

// ActivityTypeUIDesign — a UI-design CONCEPT activity (G-* prefix, ui-designer,
// coding=false). It stops at the design artifact; the SPA surfaces realizing it are
// separate ActivityTypeFrontend activities.

// ActivityTypeIntegration — an I-* use-case integration activity: wiring and verifying
// already-constructed components end-to-end. It has no construction of its own.

// ActivityTypeRequirements — Table 11-1 #1: the mission → glossary → volatilities →
// core-use-cases chain that used to be the design rail's first four steps, carried in
// the plan as one activity with those four phases.

// ActivityTypeArchitecture — Table 11-1 #2: the System model and its four views, drawn
// and validated against the call chains in a single phase.

// ActivityTypeProjectDesign — Table 11-1 #3: the deterministic SDP review. Its one
// phase holds one task, the M0 gate — nothing is dispatched into it.

// String returns the canonical wire name.
func (t ActivityType) String() string {
	switch t {
	case ActivityTypeFrontend:
		return "frontend"
	case ActivityTypeTesting:
		return "testing"
	case ActivityTypeDeployment:
		return "deployment"
	case ActivityTypeDocumentation:
		return "documentation"
	case ActivityTypeUIDesign:
		return "uiDesign"
	case ActivityTypeIntegration:
		return "integration"
	case ActivityTypeMachineClient:
		return "machineClient"
	case ActivityTypeMilestone:
		return "milestone"
	case ActivityTypeRequirements:
		return "requirements"
	case ActivityTypeArchitecture:
		return "architecture"
	case ActivityTypeProjectDesign:
		return "projectDesign"
	case ActivityTypeService:
		// The zero value.
		return "service"
	}
	// Unreachable for the ten defined ActivityType values above (the exhaustive
	// linter enforces that every real variant has its own case); kept as a
	// defensive fallback for an out-of-range ordinal.
	return "service"
}

// TestingVariant discriminates the three N-* testing activity sub-types. Only
// meaningful when ActivityType == ActivityTypeTesting. Variant is chosen from the
// activity name prefix (N-STH → Harness, N-PERF → Perf, N-QA → QAProcess). The former
// Plan (N-STP, ordinal 0) and SystemTest (N-IT, ordinal 3) variants are retired with
// the system test plan (deterministic component testing, spec §7); those ordinals are
// never reused.

// N-STH: test harness construction
// N-PERF: performance rig
// N-QA: QA process definition

// TestVariantNone (the zero value) is what every non-testing activity carries. It is
// not a testing variant and it is not the retired ordinal-0 "plan" coming back under
// another name: a tester-owned id that names no surviving variant does not classify
// as Testing at all (deriveVariant).

// String returns the canonical wire name, and "" for an out-of-range (retired)
// ordinal. "none" names no lifecycle: LifecycleKeyFor spells a testing key only for
// ActivityTypeTesting, and lifecycleFor falls back to service.
func (v TestingVariant) String() string {
	switch v {
	case TestVariantHarness:
		return "harness"
	case TestVariantPerf:
		return "perf"
	case TestVariantQAProcess:
		return "qaProcess"
	case TestVariantAcceptancePlan:
		return "acceptancePlan"
	case TestVariantAcceptance:
		return "acceptance"
	case TestVariantNone:
		return "none"
	}
	return ""
}

// ActivityMethodPhase is one App-A internal phase within a construction activity.
// It is a canonical lowercase phase-id string (not an ordinal enum). The ordered
// phase SET for a given ActivityType is defined by phaseSetFor (Task 2); this file
// only declares the type and all known phase-id constants.
//
// Using a string type (rather than int) means the JSON wire encoding is the
// constant value itself — no MarshalJSON/UnmarshalJSON boilerplate needed.

// String returns the phase id (the underlying string value).
func (p ActivityMethodPhase) String() string { return string(p) }

// Service / shared phase ids (v3 design §1a and §1b).
// NOTE: the "Phase" prefix is shared with the project-lifecycle Phase type
// (artifactmodel.go). To avoid name collision, these constants use the
// "MethodPhase" prefix.

// SRS / UX requirements / provisioning spec / doc outline
// service contract (Service only); maps to DD cast
// test plan slice (Service/Frontend only)
// code / manifest / harness / doc authoring
// integration + convergence verification

// ActivityBuildStatus is the finer build-status lens (ux-mock parity) for activities
// that have a corpus presence. Coarser eligible/blocked/not-started are DERIVED in the
// webApp from the network + done-set and are not seeded here.

// BuildInConstruction — a construction log exists, work in progress (zero value).

// BuildInReview — a construction log exists without a passing review.

// BuildIntegrated — construction log + a passing review exist.

// BuildFailed — the build reached a terminal FAILURE (paired with
// ActivityConstructionFailed). The work did not integrate; the node is failed,
// not in-construction/in-review/integrated.

// String returns the canonical wire name (matches the ux-mock BuildStatus union).
func (s ActivityBuildStatus) String() string {
	switch s {
	case BuildInReview:
		return "in-review"
	case BuildIntegrated:
		return "integrated"
	case BuildFailed:
		return "failed"
	case BuildInConstruction:
		return "in-construction"
	}
	// Unreachable for the four defined ActivityBuildStatus values above (the
	// exhaustive linter enforces that every real variant has its own case); kept
	// as a defensive fallback for an out-of-range ordinal.
	return "in-construction"
}

// ProducedArtifact is one artifact a construction activity produced (a frozen service
// contract, the built code). SEEDED from the corpus (a contract file / a construction
// log). Mirrors the ux-mock ActivityArtifact card fields.

// "service-contract" | "code"

// corpus-relative path, e.g. "implementation/contracts/webClient.md"

// ConstructionProgress holds the project-level construction tracking framing scalars
// (ux-mock CONSTRUCTION_SUMMARY subset). Seeded; EV is derived, not stored.

// ProfilePhase pairs a canonical ActivityMethodPhase with its per-profile weight
// and human-facing display label. The phase id is ALWAYS one of the five canonical
// ids (Requirements/DetailedDesign/TestPlan/Construction/Integration) so the shared
// earned-value/progress formula (Appendix A) stays uniform across all activity
// types; only the label and weight vary per profile.

// Profile is the per-activity-type preset over the ONE canonical lifecycle: an
// ordered subset of the five canonical phases with weights and display labels.
// It is NOT a distinct lifecycle — it is weights + labels + a phase subset over
// the single shared phase vocabulary (Righting Software, Appendix A / Table A-1).

// PhaseIDs returns the ordered canonical phase ids for this profile — the sequence
// the construction pump dispatches.
func (pr Profile) PhaseIDs() []ActivityMethodPhase {
	ids := make([]ActivityMethodPhase, len(pr.Phases))
	for i, p := range pr.Phases {
		ids[i] = p.Phase
	}
	return ids
}

// toPhaseCompletions materializes the profile into the store's PhaseCompletion
// slice (seeded, all Completed=false).
func (pr Profile) toPhaseCompletions() []PhaseCompletion {
	out := make([]PhaseCompletion, len(pr.Phases))
	for i, p := range pr.Phases {
		out[i] = PhaseCompletion{Phase: p.Phase, Weight: p.Weight, Label: p.Label}
	}
	return out
}

// THE LIFECYCLE IS DATA, NOT A GO TABLE. profileRows used to state each activity type's
// phases, weights, labels, work/gate words and exit criteria right here — platform-fixed
// method content in a ResourceAccess package, which is the wrong layer for it (spec §3).
// The one source is now lifecycles.json in the method-assets release pinned in go.mod:
// the same bytes cmd/gen-lifecycles renders into the webApp, so the server and the SPA
// cannot disagree about what a Service activity's Detailed Design phase is called or
// weighs. What remains here is the ADAPTER — the questions this package's callers
// already ask, answered out of that data.

// lifecycleFor is the total lookup behind every function below. An activity type outside
// the data falls back to the service lifecycle, exactly as profileRows' default arm did:
// every caller (hydrateConstructionActivity, ResolveConstructionRow, phaseSetFor) passes
// a value ClassifyActivity produced, and TestEveryActivityTypeResolvesToALifecycle pins
// that each of those resolves, so the fallback is unreachable rather than lenient.
func lifecycleFor(t ActivityType, v TestingVariant) methodassets.Lifecycle {
	if lc, ok := methodassets.LifecycleFor(LifecycleKeyFor(t, v)); ok {
		return lc
	}
	lc, _ := methodassets.LifecycleFor(ActivityTypeService.String())
	return lc
}

// dispatchTaskIn is a lifecycle phase's single work task — what an agent is dispatched
// to do, as opposed to the review that gates it. The zero task for a phase the lifecycle
// does not carry, and for a phase whose work is not dispatched at all (projectDesign's
// gate stands over a computed artifact).
func dispatchTaskIn(lc methodassets.Lifecycle, p ActivityMethodPhase) methodassets.LifecycleTask {
	for _, task := range lc.Tasks {
		if task.Phase == string(p) && task.Kind == methodassets.LifecycleTaskDispatch {
			return task
		}
	}
	return methodassets.LifecycleTask{}
}

// ProfileFor returns the canonical-phase profile for an activity type (and testing
// variant, meaningful only when t == ActivityTypeTesting): the phases that type's
// lifecycle carries, in lifecycle order, with their earned-value weights and labels.
// Weights sum to 100 within each profile (the platform's own lifecycles_test.go).
func ProfileFor(t ActivityType, v TestingVariant) Profile {
	lc := lifecycleFor(t, v)
	phases := make([]ProfilePhase, len(lc.Phases))
	for i, ph := range lc.Phases {
		phases[i] = ProfilePhase{Phase: ActivityMethodPhase(ph.ID), Weight: ph.Weight, Label: ph.Label}
	}
	return Profile{Phases: phases}
}

// constructionprogress.go implements the App-A §2 weighted-progress formulas as
// pure functions (no I/O, no Temporal). Called at read time by the caller
// (projectManager.GetProject / constructionManager) — never persisted, so progress
// can never drift from the Phases completion record.

// ActivityProgress returns the App-A §2 progress for one activity: the sum of
// Phase.Weight for all Completed phases (0–100). Returns 0 for an activity whose
// lifecycle has resolved nothing complete. Pure: no I/O.
//
// It takes the RESOLVED phase set, not the row. It used to take the row and sum its
// STORED slice — including the stored weights the resolver overrides — which is now
// nothing at all: with the slice gone, a row-shaped signature would return 0 for every
// activity in the project and collapse earned value to zero without a single test
// failing. The resolver's set is the one answer every other reader derives from
// (ResolvePhaseCompletions), so earned value derives from it too.
func ActivityProgress(resolved []PhaseCompletion) int {
	sum := 0
	for _, pc := range resolved {
		if pc.Completed {
			sum += pc.Weight
		}
	}
	return sum
}

// ProjectEarnedValue returns the App-A §2 project-level earned value as a fraction
// in [0, 1]: Σ(E_i × A_i(t)) / Σ E_i, where E_i = effortDays[activityID] and
// A_i(t) = ActivityProgress / 100. Activities not present in effortDays contribute
// E_i = 1.0 (equal weighting default). Returns 0 for empty input or zero total effort.
// Pure: no I/O.
//
// meta is the committed activity list indexed by id — the row's classification input, so
// each row's progress is summed over the SAME resolved phase set the construction view
// renders. A row the classifier refuses to type contributes no progress but still
// contributes its effort: refusing to type a row is not a claim that it did nothing.
func ProjectEarnedValue(rows []ActivityExecution, meta map[string]ActivityItem, effortDays map[string]float64) float64 {
	if len(rows) == 0 {
		return 0.0
	}
	var totalEffort float64
	var earnedEffort float64
	for _, row := range rows {
		e := 1.0
		if effortDays != nil {
			if v, ok := effortDays[row.ActivityID]; ok {
				e = v
			}
		}
		_, _, resolved, _ := ResolveConstructionRow(row, meta[row.ActivityID])
		earnedEffort += e * float64(ActivityProgress(resolved)) / 100.0
		totalEffort += e
	}
	if totalEffort == 0 {
		return 0.0
	}
	return earnedEffort / totalEffort
}

// StaleCause is the ADDITIVE stale-cause record for the F38 staleness rail.
//
// When an upstream artifact re-commits (an amendment), commitTransition flags every
// already-committed DOWNSTREAM slot StaleBasis. StaleBasis alone answers "is this slot's
// basis shifted?" but not "shifted BY WHAT?" — so the UI can only show a bare "stale"
// chip. StaleCause records the CAUSE: which upstream slot amended, and its NEW revision
// after that amendment, so the read model can say e.g. "Volatilities rev 2 changed after
// this was committed".
//
// It is purely additive and backward-compatible:
//   - omitempty everywhere: a non-stale slot carries no cause, and the on-disk shape is
//     byte-identical for every slot the rail never touched.
//   - NO migration: a slot that went stale BEFORE this field existed reads back with a
//     nil cause (StaleBasis true, StaleBasisCause nil). Absent cause is allowed — readers
//     treat it as "stale, cause unknown".
type StaleCause struct {
	// UpstreamKind is the wire name of the upstream artifact kind whose amendment shifted
	// this slot's basis (e.g. "volatilities").
	UpstreamKind string `json:"upstreamKind"`
	// UpstreamRevision is that upstream slot's commit/revision count AFTER the amendment
	// that caused this slot to go stale (e.g. 2 — "rev 2 changed after this was committed").
	UpstreamRevision int64 `json:"upstreamRevision"`
}

// corpusderive.go holds the PURE corpus→typed-state derivation rules (Task 2). No
// filesystem access — Task 3 (cmd/seed-construction) does the IO and feeds these the
// observed CorpusPresence. Reproducible, deterministic, unit-testable.

// CorpusPresence is what the corpus scanner observed for one activity id.

// a log/<id>.md exists
// a matching *-review.md / -R log exists (passing)
// a contracts/<component>.md exists
// corpus-relative path to the contract, when HasContract

// deriveVariant maps a testing activity id prefix to its TestingVariant. ok is false
// for an id that is no testing variant at all — including N-STP and N-IT, whose
// variants are retired (spec §7) — and ClassifyActivity then treats the activity as
// not-Testing and lets the remaining rules classify it.
func deriveVariant(activityID string) (v TestingVariant, ok bool) {
	id := strings.ToUpper(activityID)
	switch {
	case strings.HasPrefix(id, "N-STH"):
		return TestVariantHarness, true
	case strings.HasPrefix(id, "N-PERF"):
		return TestVariantPerf, true
	case strings.HasPrefix(id, "N-QA"):
		return TestVariantQAProcess, true
	case strings.HasPrefix(id, "N-ATP"):
		return TestVariantAcceptancePlan, true
	case id == acceptanceMilestoneID:
		return TestVariantAcceptance, true
	default:
		return TestVariantNone, false
	}
}

// THE RETIRED SENTINEL (stage 4b1 Task 10). ErrDesignActivityNotDispatchable used to
// come back from ClassifyActivity — WITH the resolved design ActivityType — for the three
// reserved design-prefix ids, because the construction pump would otherwise have run a
// design slash-command as a construction pipeline (08-30 S2 ruling). It is GONE: the
// generic DeliveryActivityWorkflow walks the three design lifecycles' task DAGs through
// the same strategy table it walks every other lifecycle with, so "classifiable but not
// dispatchable" is no longer a state this platform has. The TABLE below survives — every
// reader still needs the id → type mapping — and eleven call sites that selected on the
// sentinel now read the type they were always given.
//
// designActivityTypes is the exact-id table for the three reserved design activities
// DerivePlan emits as the plan's fixed prefix. An EXACT id match is the whole rule: the
// derivation is the only writer of these ids (validateAdditive refuses an additive that
// shadows one), so the match is stable and total, and no new ActivityItem field has to
// be invented to carry a fact the id already states.
var designActivityTypes = map[string]ActivityType{
	"requirements":  ActivityTypeRequirements,
	"architecture":  ActivityTypeArchitecture,
	"projectDesign": ActivityTypeProjectDesign,
}

// designActivityType reports the design ActivityType of one of the three reserved
// design-prefix ids, and false for every other activity.
func designActivityType(id string) (ActivityType, bool) {
	t, ok := designActivityTypes[id]
	return t, ok
}

// acceptanceMilestoneID is the id of the use-case acceptance milestone (Amendment C): the one
// derived activity that runs a venue job and no agent. Like the three design ids it is classified
// by its exact id, which the derivation alone writes (validateAdditive refuses an additive that
// shadows it).
const acceptanceMilestoneID = "M-ACCEPT"

// milestoneActivityTypes is the exact-id table of the milestone activities: each the node that
// runs one milestone's job, with the variant its lifecycle key (milestone:<variant>) is spelled from.
var milestoneActivityTypes = map[string]struct {
	typ     ActivityType
	variant TestingVariant
}{
	acceptanceMilestoneID: {ActivityTypeMilestone, TestVariantAcceptance},
}

// milestoneActivityType reports the milestone type and variant of an exact milestone id.
func milestoneActivityType(id string) (ActivityType, TestingVariant, bool) {
	m, ok := milestoneActivityTypes[id]
	return m.typ, m.variant, ok
}

// ClassifyActivity determines an activity's canonical (ActivityType, TestingVariant)
// pair from the facts that EXIST AT DISPATCH TIME: its id, the owning workerClass, the
// coding flag, and the Client surface it builds (if any) — all authored into the committed
// Phase-2 activity list. surface is the Client's own design choice carried on the plan
// (Component.surface); it replaced a guess from the U-SPA id prefix. It supersedes the id-prefix-only DeriveType, whose N-* prefix arm
// conflated genuine testing (N-IT/N-STP/N-PERF/N-QA/N-STH) with infra (N-ENV/N-SC/
// N-CI), deployment (N-DEPLOY/N-HARD) and documentation (N-DOC/N-SCHEMA/N-ADR), and
// so handed an infra activity a testing slash-command (the N-ENV defect: the agent
// correctly refused to author a testing artifact, the executor read "no commits" as
// failure, and the activity died of VarianceExhausted).
//
// It deliberately does NOT take hasServiceContract. A service contract is a
// BACKWARD-LOOKING corpus observation: it is produced by the detailed-design PHASE of
// the very activity being dispatched, so it cannot exist when the dispatch decision is
// made. Consulting it here would be the same category error as the original bug.
//
// Precedence, in order — the first matching rule wins, and there is NO default arm:
//
//  0. one of the three reserved design ids (designActivityType) → its design type. It
//     must be checked FIRST: all three are authored system-architect/coding=false, so
//     rule 6 would type them Documentation and the pump would resolve a construction
//     phase profile for a design lifecycle.
//     0b. the milestone id M-ACCEPT (milestoneActivityType) → the milestone type with its
//     variant; checked beside rule 0 for the same reason
//  1. workerClass ∈ {software-tester, test-engineer, qa-engineer} AND the id names a
//     testing variant (deriveVariant ok) → Testing with that variant; an id that names
//     none (N-STP/N-IT are retired, spec §7) falls through to the rules below
//  2. workerClass == "ui-designer"    → Frontend when coding, else UIDesign
//  3. surface web | mcpApp            → Frontend
//     surface rest | mcpTools          → MachineClient
//     surface ""                       → skip this rule
//  4. id prefix I-                    → Integration
//  5. coding == true                  → Service
//  6. workerClass ∈ {system-architect, project-manager, product-manager} → Documentation
//  7. workerClass ∈ {senior-developer, junior-developer}                 → Deployment
//  8. otherwise                       → error (the activity is unclassifiable; repair
//     is to amend workerClass or coding in the committed activity list)
//
// EVERY error arm now means the SAME thing — "no type could be resolved" — which is what
// retiring ErrDesignActivityNotDispatchable bought (stage 4b1 Task 10). Rule 0 used to be
// the one arm that returned a meaningful type ALONGSIDE an error, so every caller had to
// select on errors.Is and a caller that merely asked `err != nil` refused a row it could
// have rendered. `err != nil` is now the whole question.
//
// The returned TestingVariant is meaningful only when the type is Testing; it is the
// zero value (no variant) otherwise.
func ClassifyActivity(id, workerClass string, coding bool, surface Surface) (ActivityType, TestingVariant, error) {
	if typ, ok := designActivityType(id); ok {
		return typ, 0, nil
	}
	// A milestone id is exact too, and is checked beside the design ids for the same reason: it is
	// authored system-architect/coding=false, which rule 6 would type Documentation.
	if typ, variant, ok := milestoneActivityType(id); ok {
		return typ, variant, nil
	}
	switch workerClass {
	case "software-tester", "test-engineer", "qa-engineer":
		if v, ok := deriveVariant(id); ok {
			return ActivityTypeTesting, v, nil
		}
	case "ui-designer":
		if coding {
			return ActivityTypeFrontend, 0, nil
		}
		return ActivityTypeUIDesign, 0, nil
	}
	if surface != "" {
		kind, err := projectmodel.ParseSurface(string(surface))
		if err != nil {
			return ActivityTypeService, 0, fmt.Errorf("activity %s: %w", id, err)
		}
		switch kind.(type) {
		case projectmodel.WebSurface, projectmodel.MCPAppSurface:
			return ActivityTypeFrontend, 0, nil
		case projectmodel.RESTSurface, projectmodel.MCPToolsSurface:
			return ActivityTypeMachineClient, 0, nil
		}
	}
	if strings.HasPrefix(strings.ToUpper(id), "I-") {
		return ActivityTypeIntegration, 0, nil
	}
	if coding {
		return ActivityTypeService, 0, nil
	}
	switch workerClass {
	case "system-architect", "project-manager", "product-manager":
		return ActivityTypeDocumentation, 0, nil
	case "senior-developer", "junior-developer":
		return ActivityTypeDeployment, 0, nil
	}
	return ActivityTypeService, 0, fmt.Errorf(
		"activity %s: workerClass %q with coding=%v matches no classification rule", id, workerClass, coding)
}

// ClassifyType is the VIEW-MODEL classification lens over ClassifyActivity. It adds one
// signal a dispatch does not have: hasServiceContract, a backward-looking observation that
// an activity DID build a component, which wins over every rule below it. Only the
// backfill-attempts migration has such an observation (a legacy row's ContractRef); a
// live execution row does not, so ResolveConstructionRow passes false.
//
// It is STRICT. It used to be lenient — an unclassifiable activity fell back to
// Deployment so that the row would still render. That fallback silently mistyped 60 of
// 69 committed construction records, because the slot-9 activity ids
// ("C-agentic-job-access") and the .activityConstruction keys ("C-AA") intersect in
// only 9 places, so the ActivityItem lookup returned a zero value for the rest.
//
// The type selects the profile, which selects the task vocabulary, which IS the row set
// of the construction list view. A wrong type therefore fabricates an entire lifecycle.
// The second return value is ok: when false the caller MUST render the row as
// Unclassified with NO lifecycle sub-rows at all. An honest blank beats a plausible lie.
func ClassifyType(id, workerClass string, coding bool, surface Surface, hasServiceContract bool) (ActivityType, bool) {
	if hasServiceContract {
		return ActivityTypeService, true
	}
	typ, _, err := ClassifyActivity(id, workerClass, coding, surface)
	// A design activity needed a tolerance here until stage 4b1 Task 10: rule 0 handed back
	// its type WITH ErrDesignActivityNotDispatchable, so this lens had to let that one error
	// through or it would have refused to render a row that has a type, a lifecycle and
	// committed artifacts behind it. The sentinel is gone, so the tolerance is gone with it:
	// whatever ClassifyActivity refuses now is genuinely untypeable.
	if err != nil {
		return ActivityTypeService, false
	}
	return typ, true
}

// ResolveConstructionRow resolves everything a reader of ONE stored construction row
// must agree about: its classified type/variant and the reconciled phase set derived
// from them. It is the ONE classification of a row. The systemdesign Manager's
// construction view-model (the row chips and the EV curve) and
// EffectiveConstructionPhase (the construction pump and the catalog's
// construction-complete signal) all read it, so the screen and the pump cannot classify
// the same row two ways. It used to live in the systemdesign Manager as
// classifiedRowView, where the pump could not reach it.
//
// meta is the row's committed Phase-2 ActivityItem (the zero value when the activity is
// not in the committed list). classified == false means ClassifyType refused to type
// the row: typ and variant are then meaningless and resolved is nil, so the caller
// asserts nothing about the row.
//
// The row is classified by meta.Name, the id the committed plan knows the activity by,
// and by r.ActivityID only when the activity is not in the committed list (meta is then
// the zero value). The plan's item is the authority on what the activity is; the row's
// ActivityID is a copy of its map key, and the workerClass and coding flag the rule also
// reads come from the same item, so the id must too.
func ResolveConstructionRow(
	r ActivityExecution,
	meta ActivityItem,
) (typ ActivityType, variant TestingVariant, resolved []PhaseCompletion, classified bool) {
	id := meta.Name
	if id == "" {
		id = r.ActivityID
	}
	// hasServiceContract is false: an execution row carries no produced-artifact record
	// (the list and its only writer, CommitActivityArtifacts, were deleted in dct4), so a
	// row is typed by the committed plan's item alone.
	typ, classified = ClassifyType(id, meta.WorkerClass, meta.Coding, meta.Surface, false)
	if !classified {
		return typ, variant, nil, false
	}
	if typ == ActivityTypeTesting || typ == ActivityTypeMilestone {
		variant, _ = deriveVariant(id)
	}
	return typ, variant, ResolvePhaseCompletions(ProfileFor(typ, variant), r.Attempts), true
}

// ResolvePhaseCompletions produces the ONE phase set that every reader of a row derives
// from: the construction view's emitted sub-rows, its coarse BuildStatus/Phase chip, and
// EffectiveConstructionPhase. So none of them can disagree over the same row (task 11
// item 2).
//
// THE PHASE ROW SET COMES FROM THE PROFILE; THE LEDGER SUPPLIES THE STATE. There is no
// longer a stored slice to reconcile against it — that was the two-answers-to-one-question
// the stage removes (spec §5.3) — so the profile is the whole inventory and
// phaseCompleteFromAttempts is the whole state. The profile is derived from the committed
// architecture via the row's type as classified at READ time, which is also the type that
// selects the task vocabulary the ledger is written in, so the two cannot drift.
//
// The materialization is why a row with an attempt ledger resolves to a full profile-
// ordered set rather than to only the phases the ledger mentions. It is NOT render-time
// synthesis: it is deterministic from ProfileFor, and spec §7.1 states the phase rows
// always exist and only their STATE is unknown.
//
// Honest-empty is preserved where it belongs: a row with no ledger at all has nothing to
// resolve and asserts nothing (nil out), exactly as an unclassified row does.
//
// App A's completion rule: a lifecycle phase is complete iff its GATE task's latest
// attempt passed. A phase whose gate task has no attempt is a phase the ledger has no
// opinion about, and it materializes UNKNOWN — rendered as not-yet-complete, claimed as
// nothing. That is the honest answer, and phaseCompleteFromAttempts reports both halves
// of it — (complete, decided) — so the distinction lives in ONE named implementation.
//
// The gate attempt also supplies the phase's completion CLOCK and its artifact: a phase
// completed at a time nobody recorded would be a fact half-derived, so the derivation
// takes both from the attempt that decided it.
func ResolvePhaseCompletions(
	profile Profile,
	attempts []TaskAttempt,
) []PhaseCompletion {
	if len(attempts) == 0 {
		return nil
	}
	// T4: an uncited testing pass does not close the Integration phase (QualifiedAttempts).
	attempts = QualifiedAttempts(testsScenarios(profile), attempts)
	out := make([]PhaseCompletion, 0, len(profile.Phases))
	for _, pp := range profile.Phases {
		// Weight and Label are the profile's: a uiDesign row must render 40/60, not
		// 15/20/10/40/15.
		row := PhaseCompletion{Phase: pp.Phase, Weight: pp.Weight, Label: pp.Label}
		if complete, decided := phaseCompleteFromAttempts(attempts, pp.Phase); decided && complete {
			row.Completed = true
			if gate, ok := latestAttempt(attempts, GateTaskFor(pp.Phase)); ok {
				row.CompletedAt = gate.EndedAt
				row.ArtifactRef = gate.Evidence.Ref
			}
		}
		out = append(out, row)
	}
	return out
}

// EffectiveConstructionPhase is the ONE answer to "how far has this activity got?" for
// every consumer that ACTS on it: the construction pump's eligibility scan (is it
// NotStarted? does it unblock its dependents?) and the catalog's construction-complete
// signal.
//
// THE HEAD FACTS DECIDE TERMINALITY; THE LEDGER DECIDES EVERYTHING ELSE. There is no
// stored-versus-derived precedence left to arbitrate (architect ruling Q2, 2026-09-12 is
// discharged, not overturned: the stored half it protected no longer exists), so the one
// answer is CoarsePhaseFor / CoarseBuildStatusFor over the row's resolved phase set:
//   - a recorded FailureReason is the sticky terminal, and a CompletedAt is the binary
//     exit — including RecordActivityExited's Done-but-not-integrated Skipped/TakenOver
//     shape, which still unblocks its dependents without claiming integration.
//   - otherwise the attempt ledger decides, through the same ResolveConstructionRow set
//     the construction view renders for that row.
//   - a row ClassifyType refuses to type resolves nothing, so only its head facts speak.
//     Nothing is recorded, so nothing is claimed.
//
// The construct workflow's resume seed reads the row the same way
// (ResolvePhaseCompletions; constructactivity.go seedResumeFromLedger).
func EffectiveConstructionPhase(r ActivityExecution, meta ActivityItem) (ActivityConstructionPhase, ActivityBuildStatus) {
	_, _, resolved, _ := ResolveConstructionRow(r, meta)
	return CoarsePhaseFor(r, resolved), CoarseBuildStatusFor(r, resolved)
}

// CurrentLifecyclePhase is the phase an activity is working IN: the first phase of its
// profile-ordered resolved set that is not complete. Empty when the set is empty or every
// phase is complete — in neither case is there a phase in progress to name.
//
// It lives HERE, beside the other read-path derivations, because three callers need the
// same answer and each had its own copy of the loop: the construction view's CurrentPhase,
// the pump's reconstruction of the dispatch running now, and pendingResume's fromPhase. It
// replaces the stored CurrentPhase the row no longer carries (spec §5.3), and it is the
// more trustworthy of the two: the stored field was stamped at phase entry and never
// cleared, so a row that had moved on still named the phase it was stamped in.
func CurrentLifecyclePhase(resolved []PhaseCompletion) ActivityMethodPhase {
	for _, pc := range resolved {
		if !pc.Completed {
			return pc.Phase
		}
	}
	return ""
}

// PumpWroteRow reports whether a pump has opened this row: it carries a start stamp. It
// is named once (architect (D), D.1.1) so every reader that must tell an opened row from
// a ledger-only one asks the same question. OpenActivity — the child workflow's first
// durable write — stamps StartedAt, so a row the pump has begun always satisfies it, and
// a row the backfill reconstructed (attempts, no head facts) never does.
func PumpWroteRow(r ActivityExecution) bool {
	return r.StartedAt != nil
}

// activityExitRecorded reports whether this row carries the activity's BINARY EXIT — the
// one head fact an activity writes only after its work is on main, and therefore the only
// fact a DEPENDENT may be admitted against.
//
// It is named, beside PumpWroteRow, for the same reason PumpWroteRow is named: the reader
// that must tell "this activity is over" from "this activity's ledger has nothing left to
// run" should ask ONE question with the measurement that forced the distinction written next
// to it (ResolveDependencySatisfied). It stays UNEXPORTED because that reader is in this
// package: PumpWroteRow is exported only because the delivery Manager's own eligibility rule
// calls it, and an exported identifier here is one more entry the encapsulation gate's
// allowlist would have to carry for no second caller.
//
// It reads CompletedAt alone. It deliberately does NOT also test TailFailureDetail: a row
// whose exit landed and whose tail then broke IS exited, and whether that still satisfies a
// dependent is CoarsePhaseFor's answer (ActivityConstructionCompletedNotLanded, which is not
// Done) — one rule, in the place that already owns it. Nor does it test StartedAt: whether an
// UNEXITED row's ledger may speak for it is the CALLER's question, and only
// ResolveDependencySatisfied has a reason to ask it (see the PumpWroteRow pairing there).
func activityExitRecorded(r ActivityExecution) bool { return r.CompletedAt != nil }

// RequeuedAfterExit reports whether this row was RE-ARMED by an operator requeue after it
// exited, and is therefore dispatchable again whatever its attempt ledger resolves to.
//
// THE DEFECT IT CLOSES, and it made the re-open half-real. RecordOperatorNote{NoteRequeue}
// clears the four head facts — StartedAt, CompletedAt, FailureReason, FailureDetail — and KEEPS
// both ledgers, which is what lets the re-run seed its passed tasks instead of re-doing them.
// But with StartedAt cleared, CoarsePhaseFor falls through to the LEDGER, and a ledger whose
// every gate passed resolves Done. So the pump asked "is this dispatchable?", got Done, and
// never re-selected the activity: the re-open cleared the facts the pump reads and then handed
// it a derivation that put the terminal straight back. The post-exit design-slot-commit window
// — a Completed activity whose slots are still AwaitingReview — therefore did NOT heal in
// production, however many times an operator pressed the button.
//
// THE EVIDENCE IS THE NOTE, not a flag. The row already records the operator's requeue with a
// server clock, and the attempt ledger already records when the activity last finished work, so
// "re-armed since it exited" is a comparison between two facts the store holds rather than a
// fifth head field that would then need its own write-once rule. Concretely: the head must read
// NOT-STARTED (all four facts cleared, which only reopenTerminalRow does), and the newest
// requeue note must be NEWER than the newest RESOLVED attempt. The second half is what keeps
// this from admitting a row whose requeue predates its last run — an activity re-opened, re-run
// and finished again is finished, and its stale requeue note must not re-arm it a second time.
//
// IT DOES NOT TEST TailFailureDetail, AND THAT IS A DECISION (stage 4b3 Task 9). There are now
// FIVE head facts, not four, and the obvious move is a fifth condition here. It would add
// nothing: reopenTerminalRow clears TailFailureDetail with the other four, so a row that
// satisfies the three tests below has already had it cleared — and a fifth condition is a fifth
// thing that has to stay in step with that clear for ever. The clear is the rule; this reads its
// consequence.
func RequeuedAfterExit(r ActivityExecution) bool {
	if r.StartedAt != nil || r.CompletedAt != nil || r.FailureReason != FailureReasonUnknown {
		return false
	}
	var requeued time.Time
	for _, n := range r.OperatorNotes {
		if n.Kind == NoteRequeue && n.RecordedAt.After(requeued) {
			requeued = n.RecordedAt
		}
	}
	if requeued.IsZero() {
		return false
	}
	var lastWork time.Time
	for _, a := range r.Attempts {
		if a.Outcome == OutcomePending || a.EndedAt == nil {
			continue
		}
		if a.EndedAt.After(lastWork) {
			lastWork = *a.EndedAt
		}
	}
	return requeued.After(lastWork)
}

// DependencyResolution is the outcome of resolving one dependency id. ProblemReason is
// set (non-empty) the instant resolution meets a genuine plan-authoring defect — an id
// naming neither an activity nor a milestone, or a milestone dependency cycle — and is
// propagated unchanged back up through every enclosing recursive frame, so the caller
// always reports the FIRST defect actually encountered. ProblemKind discriminates the
// two defect CLASSES (DependencyUnresolved for a dangling id, DependencyCycle for a
// cycle) — the repair-class choice per the FailureReason ruling; ProblemReason stays
// free text WITHIN that class.
type DependencyResolution struct {
	Satisfied     bool
	ProblemReason string
	ProblemKind   FailureReason
}

// MilestonesByID indexes the network's AUTHORED milestones (M0-M5 + N-DOGFOOD, per
// NetworkMilestone) by id for O(1) lookup during dependency resolution. Built once per
// selection from the authored Network.Milestones slice — the only iteration is over that
// slice's fixed authored order, so this stays deterministic (no map-order-sensitive
// decision is ever made from it; it is purely a lookup index).
func MilestonesByID(network *Network) map[string]NetworkMilestone {
	m := make(map[string]NetworkMilestone, len(network.Milestones))
	for _, ms := range network.Milestones {
		m[ms.ID] = ms
	}
	return m
}

// ResolveDependencySatisfied resolves whether one dependency id is satisfied. It is the
// construction pump's rule, moved here (architect (D), D.3) so the pump's eligibility
// scan and the construction view's pendingResume read one copy.
//
//   - Names an ACTIVITY (present in itemByName, the authored ActivityList) —
//     satisfied iff its ActivityConstruction head-state record exists and its
//     EFFECTIVE phase is Done (EffectiveConstructionPhase: the stored Phase wherever
//     the pump wrote it, the attempt ledger only where it did not). A stored Done wins
//     even over stored Phases left incomplete, so the Skipped/TakenOver exit shape
//     still unblocks its dependents.
//   - Names a MILESTONE (present in milestones, the authored Network.Milestones) —
//     milestones never receive a head-state record of their own (they are
//     zero-duration authored event nodes, not activities), so their satisfaction is
//     DERIVED: satisfied iff every id in the milestone's OWN DependsOn is,
//     recursively, satisfied. A milestone with no DependsOn (the project-start gate)
//     is satisfied.
//   - Names NEITHER — a genuine authored-network defect — is surfaced via
//     ProblemReason/ProblemKind (DependencyUnresolved) rather than silently folded into
//     "not satisfied"; the same loud-terminal treatment as the R4-style
//     ComponentUnresolved precedent this mirrors (the construction pump's componentId
//     check / verdictBlocked), but its OWN FailureReason variant — dangling reference
//     is a different repair class from an unresolved componentId, even though both
//     escalate the same way.
//
// visiting is the set of milestone ids currently on THIS call's recursion stack.
// Re-entering an id already in it is a cycle in the authored network — reported as a
// ProblemKind==DependencyCycle problem instead of recursing forever: an authored cycle
// is a real possibility (this is data the pump does not control) and an infinite loop
// inside a Temporal workflow is far worse than a false negative, so termination is
// guaranteed unconditionally by this check, independent of any assumption that the
// network is acyclic. Every id in a cycle DOES resolve (to a milestone), which is
// exactly why this is DependencyCycle, not DependencyUnresolved — the topology is
// broken, not a dangling reference.
func ResolveDependencySatisfied(
	depID string,
	itemByName map[string]ActivityItem,
	status map[string]ActivityExecution,
	milestones map[string]NetworkMilestone,
	visiting map[string]bool,
) DependencyResolution {
	if ms, isMilestone := milestones[depID]; isMilestone {
		if visiting[depID] {
			return DependencyResolution{ProblemKind: DependencyCycle, ProblemReason: fmt.Sprintf(
				"milestone dependency cycle detected: %q depends (directly or transitively) on itself", depID)}
		}
		visiting[depID] = true
		defer delete(visiting, depID)
		for _, sub := range ms.DependsOn {
			r := ResolveDependencySatisfied(sub, itemByName, status, milestones, visiting)
			if r.ProblemReason != "" {
				return r
			}
			if !r.Satisfied {
				return DependencyResolution{Satisfied: false}
			}
		}
		return DependencyResolution{Satisfied: true}
	}
	if item, isActivity := itemByName[depID]; isActivity {
		s, exists := status[depID]
		if !exists {
			return DependencyResolution{Satisfied: false}
		}
		// THE BINARY EXIT IS WHAT UNBLOCKS A DEPENDENT, AND NOTHING ELSE IS (wedge #6,
		// measured on the second paid todomvc run). CoarsePhaseFor has TWO ways to answer
		// Done and only one of them is an exit: the head fact CompletedAt, which the activity
		// writes AFTER its work is on main, and — falling through it — the attempt LEDGER,
		// which resolves Done the instant every gate task has a passed attempt. The ledger's
		// answer is minutes early: between the last gate and the exit sit the branch merge and
		// the design slot commits, which are the whole of "the work landed".
		//
		// WHAT THAT COST: `requirements` passed its last gate at 05:07:05.7Z, the pump opened
		// `architecture` at 05:07:06.976Z on the strength of it, and the four CommitArtifact
		// writes that put mission, glossary, volatilities and coreUseCases on main did not
		// land until 05:07:07.x-05:07:08Z. `activity/architecture` was therefore cut from a
		// main at v32 — the birth seed, slots {9,10} — while main ended at v40 with all four;
		// getCommittedSlot reported every one of them "not committed yet" and the draft had
		// nothing to be grounded in. The agent refused to invent a System, which is the only
		// reason the run failed loudly instead of shipping a fabricated architecture.
		//
		// AND THE RULE IS KEYED ON PumpWroteRow, WHICH IS WHAT KEEPS ARCHITECT RULING Q2
		// (Task 7a) INTACT. The ledger arm is not wrong; it answers for a row that has
		// NOTHING ELSE. The migration backfill reconstructed rows from history for activities
		// whose work really is on main, and it could not synthesise head facts for them — no
		// StartedAt, no CompletedAt, a fully passed ledger — so for those rows the ledger is
		// the only record there is and it is Done to the pump, exactly as Q2 ruled. A row the
		// pump OPENED is the opposite case: StartedAt says the platform is walking it in this
		// era, so its exit is a fact the platform will write, and a complete ledger on it means
		// only "every gate passed" — which happens BEFORE the merge tail runs. The same
		// discriminator already separates these two readings in isActivityDispatchable; this
		// is the one named question asked by its second reader.
		if PumpWroteRow(s) && !activityExitRecorded(s) {
			return DependencyResolution{Satisfied: false}
		}
		effective, _ := EffectiveConstructionPhase(s, item)
		return DependencyResolution{Satisfied: effective == ActivityConstructionDone}
	}
	return DependencyResolution{ProblemKind: DependencyUnresolved, ProblemReason: fmt.Sprintf(
		"dependency id %q is neither an authored activity (activityList) nor an authored milestone (network.milestones)",
		depID)}
}

// AllDepsSatisfied reports whether every dependency id for one activity resolves to
// satisfied, short-circuiting on the first unsatisfied id OR the first authoring problem
// (whichever is found first, in authored slice order). A fresh `visiting` set per
// top-level dependency id keeps unrelated dependency chains from cross-polluting each
// other's cycle detection.
func AllDepsSatisfied(
	deps []string,
	itemByName map[string]ActivityItem,
	status map[string]ActivityExecution,
	milestones map[string]NetworkMilestone,
) DependencyResolution {
	for _, dep := range deps {
		r := ResolveDependencySatisfied(dep, itemByName, status, milestones, map[string]bool{})
		if r.ProblemReason != "" || !r.Satisfied {
			return r
		}
	}
	return DependencyResolution{Satisfied: true}
}

// Layer bands (task 11, construction-UI-rewrite stage A). An activity's row is either
// positioned in the Method layer stack (Clients/Managers/Engines/ResourceAccess/
// Resources) or it is cross-cutting and belongs in the project-wide band drawn beside
// that stack — never both. Kept unexported: the wire fields they feed
// (systemdesign.ActivityExecution.Layer/LayerBand) are plain strings, so
// nothing outside this file needs the named constants, and every additional exported
// identifier is one more entry the encapsulation-gate allowlist must carry.
const (
	layerBandLayered     = "layered"
	layerBandProjectWide = "projectWide"
)

// LayerForActivity returns the Method layer an activity is DRAWN in for the layer-stack
// projection, plus its band ("layered" when it belongs in the Clients/Managers/Engines/
// ResourceAccess/Resources stack, "projectWide" when it is cross-cutting and renders in
// the side band beside it instead).
//
// An activity is drawn in the layer of the component it builds: componentLayer is that
// component's Layer.String(), which the caller resolves from the activity's componentId
// against the committed System. Every derived activity that has a component names its
// OWN — C-<id> the component it codes, R-<id> the vendor resource it provisions,
// U-SPA-<clientId> the client whose app it builds — so the join is an ordinary lookup and
// the activity id is never consulted. (It used to be: the per-manager SPA activities
// carried the MANAGER they screened as componentId, so the id prefix had to overrule the
// join. D9 removed them.)
//
// A componentless activity (a testing activity such as N-QA, and any additive — an
// additive may not carry a componentId) gets NO fake layer and renders in the project-wide band, per this repo's
// ratified utilities-sidebar convention (a side band, with no lines drawn into the
// layered stack).
//
// It lives on the server, not in TypeScript, because the same rule must hold for the
// Structurizr render-on-read and the MCP tool output: mirroring it in TS would
// re-create the hand-mirror defect class this codebase has already paid for twice.
func LayerForActivity(componentLayer string) (string, string) {
	if componentLayer == "" {
		return "", layerBandProjectWide
	}
	return componentLayer, layerBandLayered
}

// DeriveBuildStatus maps corpus presence to the finer build-status lens. integrated is
// true only when a log AND a passing review both exist.
func DeriveBuildStatus(p CorpusPresence) (ActivityBuildStatus, bool) {
	switch {
	case p.HasLog && p.HasPassingReview:
		return BuildIntegrated, true
	case p.HasLog:
		return BuildInReview, false
	default:
		return BuildInConstruction, false
	}
}

// CommandFor returns the .claude slash-command name for a (type, variant, phase) cell:
// the command of that phase's dispatch task, as the lifecycle states it. It matches a
// .claude/commands/<name>.md file.
//
// "" for a phase the profile does not carry. profileSlug used to compose a name for any
// phase at all — "deployment-requirements" for a profile with no requirements phase, a
// command file that has never existed. A caller walking ProfileFor's phases never asked
// that question; a caller that does now gets an honest empty answer instead of a
// dispatch that would 404.
func CommandFor(t ActivityType, v TestingVariant, p ActivityMethodPhase) string {
	return dispatchTaskIn(lifecycleFor(t, v), p).Command
}

// LifecycleKeyFor is the method-assets lifecycle key of an activity: the activity
// type's wire name, and "testing:<variant wire name>" for a testing activity (so QA is
// "testing:qaProcess").
//
// THE ONE PRODUCTION STATEMENT OF THE RULE. Stage 0 carried it twice — once in the
// construction Manager, once as a test-only copy here — because the parity test it
// protected could not reach across packages into a _test.go. Stage 2 deletes the Go
// lifecycle tables that duplication existed to guard, so the rule that names the data
// collapses to one home, beside CommandFor: this package owns ActivityType,
// TestingVariant and the String() wire names the key is spelled from, and it is where
// every lifecycle lookup in the server now starts.
func LifecycleKeyFor(t ActivityType, v TestingVariant) string {
	if t == ActivityTypeTesting || t == ActivityTypeMilestone {
		return t.String() + ":" + v.String()
	}
	return t.String()
}

// MethodTask is one of the twelve internal tasks of Figure A-1 (Löwy, Righting
// Software, Appendix A) — the unit BELOW a lifecycle phase and ABOVE an attempt.
//
// Figure A-1 is not a linear chain. After SRS Review the graph forks: the Test Plan
// branch (STP → STP Review) runs in parallel with the Detailed Design → Construction
// branch, and the two rejoin at Testing. Construction and Test Client are built in
// tandem (a bidirectional edge in the figure).
//
// Naming follows the R3 ruling: the bare word "phase" is banned; this level is a
// TASK, the level above it is a LifecyclePhase, one execution of a task is an Attempt.
type MethodTask string

// The twelve Figure A-1 tasks.
const (
	TaskSRS              MethodTask = "srs"
	TaskSRSReview        MethodTask = "srsReview"
	TaskSTP              MethodTask = "stp"
	TaskSTPReview        MethodTask = "stpReview"
	TaskSomeConstruction MethodTask = "someConstruction"
	TaskDetailedDesign   MethodTask = "detailedDesign"
	TaskDesignReview     MethodTask = "designReview"
	TaskConstruction     MethodTask = "construction"
	TaskTestClient       MethodTask = "testClient"
	TaskCodeReview       MethodTask = "codeReview"
	TaskIntegration      MethodTask = "integration"
	TaskTesting          MethodTask = "testing"
)

// lifecyclePhaseTasks is the phase-keyed work/gate pair, folded once over EVERY
// lifecycle the pinned method-assets ships. phaseTasks and gateTasks used to state the
// same thing as hand-authored maps here; the data states it per lifecycle now.
//
// A PHASE ID keys it, not a (type, phase) pair, for two reasons. The callers that ask
// hold a phase and no activity type — the workflow's phase walk (AgentTaskFor) and App
// A's completion rule (phaseCompleteFromAttempts → GateTaskFor) — and the data says the
// answer does not vary: the eleven construction lifecycles share the canonical five
// phase ids and name the same work and gate task under each, while the three design
// lifecycles use phase ids that collide with none of them.
// TestLifecyclePhaseTasksAreUnambiguous is what keeps that true; without it a release
// that made two lifecycles disagree would be resolved silently by insertion order.
var lifecyclePhaseTasks = buildLifecyclePhaseTasks()

type lifecyclePhaseTaskPair struct{ work, gate MethodTask }

func buildLifecyclePhaseTasks() map[ActivityMethodPhase]lifecyclePhaseTaskPair {
	out := map[ActivityMethodPhase]lifecyclePhaseTaskPair{}
	for _, lc := range methodassets.Lifecycles() {
		for _, ph := range lc.Phases {
			p := ActivityMethodPhase(ph.ID)
			out[p] = lifecyclePhaseTaskPair{
				work: MethodTask(dispatchTaskIn(lc, p).ID),
				gate: MethodTask(ph.Gate),
			}
		}
	}
	return out
}

// conditionalTasks is the sub-attempt rule of the Figure A-1 vocabulary: the two tasks
// that are NOT nodes of any lifecycle. someConstruction is Löwy's pre-design spike and
// testClient is Construction's tandem partner; spec §3 keeps both as conditional
// sub-attempts of their phase's work task, so lifecycles.json carries no node for either
// and lifecyclePhaseTasks cannot answer for them — but the attempt ledger does record
// them, and every TaskAttempt carries a denormalized Phase. The value is the lifecycle
// phase such an attempt belongs to; "" means the task IS a lifecycle node.
//
// Listed exhaustively (all twelve MethodTask values, not just the two) so `exhaustive`
// (check: [switch, map] in .golangci.yml) fails the build the moment a thirteenth task
// is added without a conscious call, rather than defaulting it to "a real node".
var conditionalTasks = map[MethodTask]ActivityMethodPhase{
	TaskSRS:              "",
	TaskSRSReview:        "",
	TaskSTP:              "",
	TaskSTPReview:        "",
	TaskSomeConstruction: MethodPhaseDetailedDesign,
	TaskDetailedDesign:   "",
	TaskDesignReview:     "",
	TaskConstruction:     "",
	TaskTestClient:       MethodPhaseConstruction,
	TaskCodeReview:       "",
	TaskIntegration:      "",
	TaskTesting:          "",
}

// GateTaskFor returns the task whose success IS the phase's binary exit criterion.
func GateTaskFor(p ActivityMethodPhase) MethodTask { return lifecyclePhaseTasks[p].gate }

// AgentTaskFor returns the phase's single AI-WORK task: the task an agent is dispatched
// to do, which the phase's gate then reviews. "" for a phase outside the vocabulary, for
// which no attribution is possible at all.
//
// This is the task an agent-work dispatch's episode is attributed to. R1's load-bearing
// distinction — "an AI task opens an episode, a review task opens the artifact under
// review" — is destroyed if a dispatch stamps the gate task instead: the agent that
// WROTE the detailed design would be recorded as having reviewed it, and a send-back
// would render designReview#1, designReview#2 (two review attempts, zero design
// attempts) instead of detailedDesign#1 → designReview#1 → detailedDesign#2.
func AgentTaskFor(p ActivityMethodPhase) MethodTask { return lifecyclePhaseTasks[p].work }

// PhaseForTask returns the lifecycle phase a task belongs to: the phase whose work or
// gate it is, or — for the two sub-attempt tasks, which no lifecycle carries a node for
// — the phase their work task belongs to. The empty phase when the task is unknown.
//
// The two acceptance lifecycles (Amendment C) reuse the task ids of the lifecycles they stand
// beside, so a task id can be in two phases: the milestone's job is `integration` and its gate
// `testing`, the acceptance test plan is `stp` and `stpReview`. The answer is then the canonical
// phase, the one that is not an acceptance phase, whatever order the map is walked in.
func PhaseForTask(t MethodTask) ActivityMethodPhase {
	var found ActivityMethodPhase
	for p, pair := range lifecyclePhaseTasks {
		if pair.work != t && pair.gate != t {
			continue
		}
		if found == "" || (isAcceptancePhase(found) && !isAcceptancePhase(p)) {
			found = p
		}
	}
	if found != "" {
		return found
	}
	return conditionalTasks[t]
}

// isAcceptancePhase is a phase of the acceptance test plan or of the acceptance milestone: the
// lifecycles whose task ids are another lifecycle's.
func isAcceptancePhase(p ActivityMethodPhase) bool {
	return p == "acceptance_plan" || p == "acceptance"
}

// TasksForProfile returns every task an activity with this profile can have as a
// lifecycle NODE: each phase's work task then its gate task, in phase order. This is the
// ROW SET of the list view: it is derived from the profile, never from storage, so the
// tasks that have not happened still render. The two sub-attempt tasks are excluded by
// construction rather than by a filter — they are not nodes (see conditionalTasks).
func TasksForProfile(pr Profile) []MethodTask {
	out := make([]MethodTask, 0, 2*len(pr.Phases))
	for _, ph := range pr.Phases {
		pair := lifecyclePhaseTasks[ph.Phase]
		if pair.work != "" {
			out = append(out, pair.work)
		}
		if pair.gate != "" {
			out = append(out, pair.gate)
		}
	}
	return out
}

// AttemptID is THE join key of the construction model: the ledger primary key, the UI
// click target, the sub-graph node label, the unit provenance applies to, and the
// TargetRef stamped onto every EpisodeRecord. n is 1-based per (activity, task).
//
// Its format must be identical everywhere it is produced. Do not inline it.
func AttemptID(activityID string, t MethodTask, n int) string {
	return fmt.Sprintf("%s:%s:%d", activityID, t, n)
}

// DesignJobMode is the dispatch shape of a design job (Plan-2 Task B1): a fresh
// draft, a PM-critique pass over a drafted artifact, or an answer to open review
// questions. It is a NEW dispatch-wire concept, not derived from ArtifactKind —
// the same kind is drafted, critiqued, and answered-against at different points
// in a design session.
type DesignJobMode string

// The three dispatch shapes a design job can take (see DesignJobMode).
const (
	DesignJobModeDraft    DesignJobMode = "draft"
	DesignJobModeCritique DesignJobMode = "critique"
	DesignJobModeAnswer   DesignJobMode = "answer"
)

// designKindSlugs backs designKindSlug — a table lookup (the gocyclo-friendly
// form of flat enum→value dispatch; the exhaustive linter's map check enforces
// a key per variant exactly as it would enforce a case).
//
// scrubbedRequirements and standardCheck carry NO SLUG (stage 4b2, founder ruling): they
// are old artifacts this project used to have. What is retired is their DRAFTABILITY —
// the slug, the command file and the critique — and not their identity: the ArtifactKind
// ordinals 2 and 7 are WIRE VALUES in every committed project.json, and their slots are
// durable history a git-as-DB exists to keep. This is the same retired-IN-PLACE the
// 2026-08-30 Phase-1 collapse already applied to these two kinds and to operationalConcepts
// (see Phase1RequiredKinds), extended from "not required for the seal" to "not draftable
// at all". Deleting the members would renumber 3..16 and silently re-key every committed
// slot in every project; deleting the slots would destroy the record this platform
// produces. The two are MAPPED TO THE EMPTY STRING rather than dropped from the table:
// `exhaustive`'s map check requires a key per variant, so naming them here is what stops
// a future kind from being retired by accident — and "" is already how designKindSlug
// spells "no command", which DesignCommandFor already treats as undispatchable.
var designKindSlugs = map[ArtifactKind]string{
	KindMission:              "mission",
	KindGlossary:             "glossary",
	KindScrubbedRequirements: "", // retired: not draftable (ordinal 2 stays)
	KindVolatilities:         "volatilities",
	KindCoreUseCases:         "core-use-cases",
	KindSystem:               "system",
	KindOperationalConcepts:  "operational-concepts",
	KindStandardCheck:        "", // retired: not draftable (ordinal 7 stays)
	KindPlanningAssumptions:  "planning-assumptions",
	KindActivityList:         "activity-list",
	KindNetwork:              "network",
	KindNormalSolution:       "normal-solution",
	KindSubcriticalSolution:  "subcritical-solution",
	KindCompressedSolution:   "compressed-solution",
	KindDecompressedSolution: "decompressed-solution",
	KindRiskModel:            "risk-model",
	KindSdpReview:            "sdp-review",
}

// designKindSlug is the ArtifactKind -> kebab .claude command-slug stem for
// design jobs. Distinct from WireName (camelCase, JSON discriminator) and
// String (PascalCase, diagnostics) — this is the THIRD, kebab-case rendering,
// and DesignCommandFor is its only caller. Unknown kinds yield "".
func designKindSlug(k ArtifactKind) string {
	return designKindSlugs[k]
}

// designKindHasCritique reports whether kind takes a critique design job at all:
// the PM critiques the four business-alignment kinds, and the ARCHITECT
// self-critiques the architecture (KindSystem — the system-critique command is
// architect-role; QA amendment 2026-07-17: the architecture reached the human
// gate with three blockers and zero internal critique, and the ratified "PM must
// not critique architecture" doctrine stands, so the critic is the architect).
// The remaining architect-owned Phase-1 kinds (volatilities, operational
// concepts) and every Phase-2 kind still skip critique entirely
// (EARMARK: extend only on live QA evidence).
//
// scrubbedRequirements moved to the false arm with stage 4b2's draftability
// retirement — a kind nothing drafts cannot be critiqued — and it is NAMED there
// rather than dropped, because gochecksumtype requires a case per variant and a
// silently-missing member is how a vocabulary change goes quiet. standardCheck
// was already there. See designKindSlugs for the whole ruling.
//
// The LOCKSTEP PIN this comment used to carry is DELETED: it named
// critiqueCriticFor in manager/systemdesign/coauthorartifact.go, a file stage 4b1
// removed. A pin pointing at a file that does not exist is worse than no pin —
// the next editor looks for the twin, does not find it, and concludes the pin is
// stale in the other direction.
func designKindHasCritique(k ArtifactKind) bool {
	switch k {
	case KindMission, KindGlossary, KindCoreUseCases, KindSystem:
		return true
	case KindScrubbedRequirements, KindVolatilities, KindOperationalConcepts,
		KindStandardCheck,
		KindPlanningAssumptions, KindActivityList, KindNetwork, KindNormalSolution,
		KindSubcriticalSolution, KindCompressedSolution, KindDecompressedSolution,
		KindRiskModel, KindSdpReview:
		return false
	default:
		return false
	}
}

// DesignCommandFor maps a design job (kind, mode, addressee) to its .claude
// command slug — the design-dispatch counterpart to CommandFor's
// construction-activity mapping above. addressee is consulted ONLY for
// DesignJobModeAnswer ("pm" | "architect" select design-answer-pm vs
// design-answer); it is ignored for draft/critique. Returns "" for
// undispatchable combinations — SdpReview in any mode (assembled server-side,
// never dispatched), critique for a kind designKindHasCritique excludes, or
// an unrecognized addressee in answer mode. Callers treat "" as a
// contract-misuse error: the caller asked for a job shape the Method doesn't
// produce.
func DesignCommandFor(k ArtifactKind, mode DesignJobMode, addressee string) string {
	if k == KindSdpReview {
		return ""
	}
	switch mode {
	case DesignJobModeDraft:
		if slug := designKindSlug(k); slug != "" {
			return slug + "-draft"
		}
		return ""
	case DesignJobModeCritique:
		if !designKindHasCritique(k) {
			return ""
		}
		if slug := designKindSlug(k); slug != "" {
			return slug + "-critique"
		}
		return ""
	case DesignJobModeAnswer:
		switch addressee {
		case "architect":
			return "design-answer"
		case "pm":
			return "design-answer-pm"
		default:
			return ""
		}
	default:
		return ""
	}
}

// reviewthread.go holds the DURABLE review-ledger logic for an ArtifactSlot — the
// pure, substrate-neutral helpers the GitStore review-ledger verbs build on
// (review-ledger feature, founder-ratified 2026-07-05). The ledger replaces the
// ephemeral client-only comment model: instead of comments living for one redraft
// round in workflow memory and being discarded on approve, they are appended to the
// slot's ReviewThread as server-minted, round-stamped entries that survive
// Stage/Reject/Withdraw and merge to main on approve.
//
// The ReviewComment type itself is GENERATED (contract.gen.go, from the projectStateAccess
// $defs) — this file owns only its behavior + status vocabulary, kept hand-written the
// same way the enum codecs (enumjson.go) and the ArtifactModel sum (slotcodec.go) are.

// ReviewComment.Status wire values — the closed status enum of a ledger entry.
// Kept as plain string constants (the CritiqueVerdictApprove/Revise precedent) rather
// than a typed ordinal enum: the value IS the camelCase wire name, the manager mirrors
// them on its own contract, and the transition legality is enforced in the verbs below.
const (
	// ReviewCommentOpen — filed by a reviewer, not yet addressed. Blocks approve.
	ReviewCommentOpen = "open"
	// ReviewCommentAnswered — the drafting agent has appended a reply. A waypoint,
	// not a close: only the reviewer resolves (design §3.3).
	ReviewCommentAnswered = "answered"
	// ReviewCommentResolved — the reviewer closed the thread. Sticky; normalization
	// never reconsiders it (resolving an unanswered thread IS dismissing it).
	ReviewCommentResolved = "resolved"
)

// ReviewComment.Type wire values — the closed type enum of a ledger entry
// (question-comments feature, founder-ratified 2026-07-05). The empty string is the
// MIGRATION-SAFE zero value: every legacy entry (and every reject/amendment comment)
// decodes to "" and is treated as a change-request. Only "question" entries are
// non-blocking asks routed to an addressee.
const (
	// ReviewCommentTypeChangeRequest — a comment that must be addressed by a redraft
	// (or waived) before approve. The default; "" normalizes to this.
	ReviewCommentTypeChangeRequest = "changeRequest"
	// ReviewCommentTypeQuestion — a clarifying question to an addressee (pm/architect)
	// answered in place WITHOUT a redraft; does NOT block approve.
	ReviewCommentTypeQuestion = "question"
	// ReviewCommentTypeStaleAck — an AUDIT entry recording that a reviewer marked a stale
	// committed artifact "reviewed — unaffected" (F45). It carries the reviewer's note, is
	// born answered, and normalization never reconsiders it (like a resolved entry) so it
	// stays a permanent, non-blocking trail entry rather than flipping open on a later stage.
	ReviewCommentTypeStaleAck = "staleAck"
)

// Review-comment addressee roles for question-type entries. Empty for change-requests.
const (
	ReviewAddresseePM        = "pm"
	ReviewAddresseeArchitect = "architect"
)

// ReviewCommentIsQuestion reports whether an entry is a question (migration-safe:
// the empty/legacy type is a change-request, never a question).
func ReviewCommentIsQuestion(c ReviewComment) bool {
	return c.Type == ReviewCommentTypeQuestion
}

// ReviewCommentBlocksApprove reports whether an OPEN entry gates approve: only an open
// CHANGE-REQUEST blocks. An open (unanswered) QUESTION is surfaced as a soft warning at
// the approve gate, never a hard block (question-comments §approve).
func ReviewCommentBlocksApprove(c ReviewComment) bool {
	return c.Status == ReviewCommentOpen && !ReviewCommentIsQuestion(c)
}

// reviewCommentID mints the STABLE, deterministic id for the comment filed at
// (round, index). Deterministic minting is what makes RejectArtifactOnBranchWithComments
// idempotent: a Temporal activity retry re-appends the SAME ids and appendReviewComments
// dedups on id, so the same reject never duplicates ledger entries (review-ledger §5).
// Index is 1-based for a friendlier id (r2c1 = round 2, first comment).
func reviewCommentID(round int64, index int) string {
	return fmt.Sprintf("r%dc%d", round, index+1)
}

// ReviewCommentID exposes the deterministic id minting so a caller that appends a fresh
// round (guaranteed collision-free) can predict the ids the append will stamp — e.g. the
// AskQuestions dispatch, which must name each question's id in the answer-job prompt.
func ReviewCommentID(round int64, index int) string {
	return reviewCommentID(round, index)
}

// appendStaleAck appends one ANSWERED staleAck audit entry (F45) recording that a reviewer
// marked the artifact "reviewed — unaffected", carrying the reviewer's note. It mints a fresh
// round (past the highest present) so its id never collides, and is born answered so it is a
// permanent non-blocking trail entry (normalization skips it). The authorRole is the reviewer.
func appendStaleAck(thread []ReviewComment, authorRole, note string) []ReviewComment {
	round := nextThreadRound(thread)
	return append(thread, ReviewComment{
		ID:         reviewCommentID(round, 0),
		Text:       staleAckText(note),
		AuthorRole: authorRole,
		Round:      round,
		Status:     ReviewCommentAnswered,
		Type:       ReviewCommentTypeStaleAck,
	})
}

// nextThreadRound returns one past the highest round present in the thread (min 1), so a
// fresh append mints collision-free ids regardless of prior reject/question rounds.
func nextThreadRound(thread []ReviewComment) int64 {
	var maxRound int64
	for _, c := range thread {
		if c.Round > maxRound {
			maxRound = c.Round
		}
	}
	return maxRound + 1
}

// staleAckText renders the audit entry body: the reviewer's note when given, else a default.
func staleAckText(note string) string {
	if note == "" {
		return "Reviewed the upstream basis change — it does not affect this artifact."
	}
	return "Reviewed — unaffected: " + note
}

// appendReviewComments appends the given round's comments to thread as OPEN entries,
// server-minting a deterministic id per (round, index), stamping the round + open status,
// and SKIPPING any id already present. The skip makes the append idempotent under Temporal
// activity retry (the same round re-appends the same ids → no duplicates). The caller
// supplies each comment's Anchor / AnchorText / Text / AuthorRole; ID / Round / Status /
// Replies / Reopened are authored here. Returns the grown thread.
func appendReviewComments(thread []ReviewComment, round int64, comments []ReviewComment) []ReviewComment {
	present := make(map[string]bool, len(thread))
	for _, c := range thread {
		present[c.ID] = true
	}
	for i, c := range comments {
		id := reviewCommentID(round, i)
		if present[id] {
			continue
		}
		thread = append(thread, ReviewComment{
			ID:         id,
			Anchor:     c.Anchor,
			AnchorText: c.AnchorText,
			Text:       c.Text,
			AuthorRole: c.AuthorRole,
			Round:      round,
			Status:     ReviewCommentOpen,
			// Born with an EMPTY reply list, not a nil one: the contract's ReviewComment
			// requires "replies" as an array, and nil encodes as JSON null.
			Replies:  []ReviewCommentReply{},
			Reopened: false,
			// Carry the caller-supplied type/addressee (question-comments): a seeded
			// question keeps its "question" type + addressee; a reject/amendment comment
			// leaves them "" (a change-request, the migration-safe default).
			Type:      c.Type,
			Addressee: c.Addressee,
		})
		present[id] = true
	}
	return thread
}

// CodecCarriesEveryMember reports which JSON members, if any, the project codec would
// DROP by rewriting stored as encoded — where encoded is the codec's own encoding of the
// value stored decoded to. It returns the sorted dot/index path of every member present
// in stored at any depth that encoded no longer holds; an empty result means the codec
// carries all of it.
//
// It exists because a writer that re-materializes part of the committed document
// (`make derived-plan-write`) has to answer one question before it replaces a member's
// bytes with the codec's: does the codec carry everything that member held? Byte
// identity is the wrong test for that. The codec NORMALIZES on decode — normalizeReviewThread
// below rewrites a legacy comment Status into the form the current vocabulary derives and
// fills the members a pre-Reopened/Replies document omitted — so a member that
// round-trips perfectly WELL can still differ byte-for-byte, and a writer that demanded
// byte identity would refuse to land the codec's own documented upgrade. Refusing the
// codec's normalizer is not safety; it is a writer that can never again rewrite a member
// the vocabulary has moved past.
//
// What is genuinely unsafe is LOSS: a member the codec does not carry (an unknown field,
// a value it cannot represent) vanishes from the encoding without a trace, and a
// comparison of decoded values cannot see it — what the model never held, it cannot miss.
// That is exactly what this reports, and it is the half no equality check can supply.
// (The complementary half — that the codec's encoding decodes back to the same Project —
// the caller asserts over the whole document.)
//
// Structural, and deliberately NOT a list of the normalizations the codec performs today:
// it asks the general question every one of them answers the same way.
func CodecCarriesEveryMember(stored, encoded json.RawMessage) ([]string, error) {
	var storedValue, encodedValue any
	if err := json.Unmarshal(stored, &storedValue); err != nil {
		return nil, fmt.Errorf("read the stored member: %w", err)
	}
	if err := json.Unmarshal(encoded, &encodedValue); err != nil {
		return nil, fmt.Errorf("read the encoded member: %w", err)
	}
	var lost []string
	collectDroppedMembers(storedValue, encodedValue, "", &lost)
	slices.Sort(lost)
	return lost, nil
}

// collectDroppedMembers walks stored and encoded in step, appending the path of every
// member stored holds that encoded does not. A member the encoding ADDS is the normalizer
// filling in what the document omitted, and is not a loss. A scalar holds no members of
// its own, so a scalar leaf contributes nothing either way — whether its VALUE changed is
// the caller's question, not this one's.
func collectDroppedMembers(stored, encoded any, path string, lost *[]string) {
	switch value := stored.(type) {
	case map[string]any:
		held, ok := encoded.(map[string]any)
		if !ok {
			*lost = append(*lost, path)
			return
		}
		for key, child := range value {
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			carried, present := held[key]
			if !present {
				*lost = append(*lost, childPath)
				continue
			}
			collectDroppedMembers(child, carried, childPath, lost)
		}
	case []any:
		held, ok := encoded.([]any)
		if !ok {
			*lost = append(*lost, path)
			return
		}
		for i, child := range value {
			childPath := fmt.Sprintf("%s[%d]", path, i)
			if i >= len(held) {
				*lost = append(*lost, childPath)
				continue
			}
			collectDroppedMembers(child, held[i], childPath, lost)
		}
	}
}

// normalizeReviewThread derives every non-sticky entry's Status from its reply
// history: the thread is ANSWERED iff its last utterance is agent-authored, and
// OPEN otherwise (no replies at all, or the reviewer got the last word). That one
// rule also implements the answered->open reopen for free — a queued reviewer
// reply landing on an answered thread makes the last utterance human, so the
// thread re-opens and blocks approve until the agent answers again.
//
// Sticky and never reconsidered: RESOLVED (a reviewer decision), staleAck entries
// (audit records), and the Reopened bit (an explicit reviewer reopen, which the
// agent clears when it replies — see appendReviewReply).
func normalizeReviewThread(thread []ReviewComment) []ReviewComment {
	for i := range thread {
		c := &thread[i]
		if c.Status == ReviewCommentResolved || c.Type == ReviewCommentTypeStaleAck {
			continue
		}
		if c.Reopened || len(c.Replies) == 0 || isReviewerRole(c.Replies[len(c.Replies)-1].AuthorRole) {
			c.Status = ReviewCommentOpen
			continue
		}
		c.Status = ReviewCommentAnswered
	}
	return thread
}

// isReviewerRole reports whether an utterance came from the human reviewer rather
// than an agent. Anything that is not a known agent role is treated as the
// reviewer, so an unrecognised author can never silently satisfy a change request.
func isReviewerRole(role string) bool {
	switch role {
	case "architect", "pm":
		return false
	default:
		return true
	}
}

// applyReviewCommentStatus applies a REVIEWER status transition. Legal:
// open->resolved and answered->resolved (close), and resolved->open (reopen).
// A reopen sets the sticky Reopened bit and PRESERVES the reply history — the
// thread is the record of the conversation, so reopening must not erase it.
func applyReviewCommentStatus(thread []ReviewComment, id, status string) ([]ReviewComment, error) {
	for i := range thread {
		if thread[i].ID != id {
			continue
		}
		from := thread[i].Status
		switch {
		case (from == ReviewCommentOpen || from == ReviewCommentAnswered) && status == ReviewCommentResolved:
			thread[i].Status = ReviewCommentResolved
			thread[i].Reopened = false
		case from == ReviewCommentResolved && status == ReviewCommentOpen:
			thread[i].Status = ReviewCommentOpen
			thread[i].Reopened = true
		default:
			return nil, fwra.New(fwra.ContractMisuse, fmt.Sprintf(
				"projectstate.SetReviewCommentStatus: illegal transition %q -> %q for comment %s (allowed: open->resolved, answered->resolved, resolved->open)", from, status, id))
		}
		return thread, nil
	}
	return nil, fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.SetReviewCommentStatus: comment %s not found in review thread", id))
}

// validReviewCommentStatus reports whether s is one of the closed wire values.
func validReviewCommentStatus(s string) bool {
	switch s {
	case ReviewCommentOpen, ReviewCommentAnswered, ReviewCommentResolved:
		return true
	default:
		return false
	}
}

// ApplyReviewBatch applies ONE submitted review batch to a thread: the fresh comments
// open new entries for round, and each reply appends an utterance to the entry it names.
// It is the single place that knows what a batch IS, so the Manager that splits an
// incoming submission into (replies, fresh comments) never has to re-implement utterance-id
// minting or the reopen-bit rule — that invariant lives here, in the layer that owns the
// ledger (ruling P2).
//
// Idempotent under Temporal activity retry on BOTH halves: appendReviewComments dedups on
// the deterministic per-(round,index) id, and a reply whose (author, text, at) is already
// present on its thread is skipped — which is exactly the retry case, since the caller
// stamps `at` from the deterministic workflow clock.
//
// The batch closes with normalizeReviewThread so the derived status is true of the ledger
// the instant it is written: a reviewer utterance landing on an ANSWERED thread re-opens it
// here rather than waiting for the next stage to re-derive it.
//
// A reply naming no entry is a NotFound — never a silently-dropped utterance.
func ApplyReviewBatch(thread []ReviewComment, round int64, comments []ReviewComment, replies []ReviewReply) ([]ReviewComment, error) {
	thread = appendReviewComments(thread, round, comments)
	for _, r := range replies {
		if reviewReplyPresent(thread, r) {
			continue
		}
		var err error
		if thread, err = appendReviewReply(thread, r.CommentID, r.AuthorRole, r.Text, r.At); err != nil {
			return nil, err
		}
	}
	return normalizeReviewThread(thread), nil
}

// reviewReplyPresent reports whether the named entry already carries this exact utterance
// — the retry guard behind ApplyReviewBatch's idempotency (see its doc).
func reviewReplyPresent(thread []ReviewComment, r ReviewReply) bool {
	for i := range thread {
		if thread[i].ID != r.CommentID {
			continue
		}
		for _, have := range thread[i].Replies {
			if have.AuthorRole == r.AuthorRole && have.Text == r.Text && have.At == r.At {
				return true
			}
		}
		return false
	}
	return false
}

// appendReviewReply appends one utterance to the thread entry with id. Appending an
// AGENT reply clears the sticky Reopened bit, so an explicitly reopened thread
// settles back to answered once the agent has actually answered again.
func appendReviewReply(thread []ReviewComment, id, authorRole, text, at string) ([]ReviewComment, error) {
	for i := range thread {
		if thread[i].ID != id {
			continue
		}
		thread[i].Replies = append(thread[i].Replies, ReviewCommentReply{
			ID:         fmt.Sprintf("%s-u%d", id, len(thread[i].Replies)+1),
			AuthorRole: authorRole,
			Text:       text,
			At:         at,
		})
		if !isReviewerRole(authorRole) {
			thread[i].Reopened = false
		}
		return thread, nil
	}
	return nil, fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.appendReviewReply: comment %s not found in review thread", id))
}

// ReviewPolicy is the per-project, committed configuration of WHICH phases require a
// human approval gate. It is the DOCUMENT, not the decision: the reviewEngine
// (internal/engine/review) computes both WHO reviews and WHETHER a human must sign off,
// and reads this document to do it. The zero value gates nothing — the construction
// loop then behaves exactly as before this feature ("pure vibes").

// GatedPhasesByType maps an ActivityType wire name ("service"/"frontend"/"testing"/...)
// to the canonical phases that require human approval for that type. It is the
// legacy/explicit mode's data, handed to the engine as the "" preset's fallback.

// Review preset values for ReviewPolicy.Preset (Task 7, local-first sophistication
// dial). "" (nil/unset) is the legacy/explicit mode — the committed GatedPhasesByType
// map, unchanged pre-preset behavior (e.g. the webApp PolicyPanel's
// ReviewPolicyFromGateIDs output). The vocabulary lives here because the WRITE path
// validates against it (constructionManager.RecordReviewPolicy) and the webApp's
// PolicyPanel writes it; the engine holds its own copy of the three strings and decides
// what they MEAN.
const (
	// ReviewPresetVibes auto-approves every draft/step — nothing gated beyond the
	// non-overridable floor (see ContractTouchesReviewFloor).
	ReviewPresetVibes = "vibes"
	// ReviewPresetCheckpoints gates only the per-activity contract/architecture commit
	// (MethodPhaseDetailedDesign) and the construction dispatch (MethodPhaseConstruction).
	ReviewPresetCheckpoints = "checkpoints"
	// ReviewPresetFull gates every phase — today's approve-everything behavior.
	ReviewPresetFull = "full"
)

// reviewFloorKeywords is the NON-OVERRIDABLE construction-dispatch gate list (data,
// not policy, per task-7-brief.md): a construction-phase dispatch of ANY activity
// whose contract touches one of these keywords always requires human approval —
// deploy/spend/schema-shaped operations stay gated under every preset, including
// "vibes". Case-insensitive substring match against each contract operation's Name.
// No preset value can widen or narrow this list. The list lives here because it is read
// off a projectstate.ServiceContract, a type no Engine may import; the boolean it
// produces is what the reviewEngine is handed.
var reviewFloorKeywords = []string{"deploy", "spend", "schema"}

// ContractTouchesReviewFloor reports whether contract carries an operation whose name
// matches a reviewFloorKeywords entry. It is the floor's sole input — computed ONCE
// per construction execution (constructactivity.go's loadReviewSnapshot start-
// snapshot) and never re-evaluated mid-loop, mirroring the policy snapshot itself.
func ContractTouchesReviewFloor(contract ServiceContract) bool {
	for _, op := range contract.Interface.Operations {
		name := strings.ToLower(op.Name)
		for _, kw := range reviewFloorKeywords {
			if strings.Contains(name, kw) {
				return true
			}
		}
	}
	return false
}

// EffectiveGate and RequiresHuman MOVED into the reviewEngine
// (internal/engine/review's requiresHuman/constructionGate) when ProposeReviews took the
// activity type, the lifecycle phase, this policy document and the floor flag — spec
// 2026-09-20 §5.4, stage 2. One component now decides both halves of the review
// question, which is what stops the kind table and the gate policy drifting apart
// again. This package keeps the DOCUMENT, the preset vocabulary, the shaping of the
// client's gate-id vocabulary into it (ReviewPolicyFromGateIDs) and the floor's data
// (ContractTouchesReviewFloor); it decides nothing.

// gateIDToPhase maps the webApp PolicyPanel's ad-hoc gate ids to canonical phases, so the
// mock vocabulary never reaches head-state. Canonical ids pass through in ReviewPolicyFromGateIDs.
var gateIDToPhase = map[string]ActivityMethodPhase{
	"svc-contract": MethodPhaseDetailedDesign,
	"svc-review":   MethodPhaseIntegration,
	"fe-approve":   MethodPhaseDetailedDesign,
	"test-plan":    MethodPhaseTestPlan,
}

// ReviewPolicyFromGateIDs builds a policy from per-type gate-id lists (canonical or ad-hoc).
func ReviewPolicyFromGateIDs(byType map[string][]string) ReviewPolicy {
	out := ReviewPolicy{GatedPhasesByType: map[string][]ActivityMethodPhase{}}
	for typ, ids := range byType {
		for _, id := range ids {
			ph, ok := gateIDToPhase[id]
			if !ok {
				ph = ActivityMethodPhase(id)
			}
			switch ph {
			case MethodPhaseRequirements, MethodPhaseDetailedDesign, MethodPhaseTestPlan,
				MethodPhaseConstruction, MethodPhaseIntegration:
				out.GatedPhasesByType[typ] = append(out.GatedPhasesByType[typ], ph)
			}
		}
	}
	return out
}

// Package projectstate is the projectStateAccess component of the aiarch
// server's ResourceAccess layer — the Temporal-free port over the project's
// HEAD-STATE aggregate (projectStateAccess.md). The Project aggregate is a
// single stored row holding current state, mutated in place by atomic business
// verbs under optimistic concurrency + idempotency. There is NO event log, NO
// projection, NO fold: the stored row IS the truth.
//
// Re-cut 2026-05-26 to typed Method models (projectStateAccess.md §0): each
// Phase-1/2 artifact is a NAMED TYPED SLOT on Project holding the canonical
// typed ArtifactModel plus its review status — not an opaque ArtifactRef.
// stageArtifactForReview carries the typed model (routed to its slot by Kind());
// commit/reject/withdraw key by ArtifactKind (the model is already in the slot).
// ArtifactRef is gone.
//
// Per The Method's layer model ([[the-method-layers]]): ResourceAccess
// components import NO Temporal. The typed Method models and the head-state
// aggregate are OWNED HERE — this is the RA that fronts them — and reached by
// every downstream layer (Manager, Engine) as a downward import. The component
// also imports framework-go/resourceaccess for the shared error model and
// IdempotencyKey, both acyclic, layer-internal edges.
//
// The component records facts; it does NOT author business decisions (Non-goal:
// no business-decision logic). The systemDesignManager reads the head-state,
// applies its Phase-1 transition gate, asks artifactValidationEngine to validate
// content, and only then calls the atomic verb here to persist the outcome.

// ProjectStateAccess — the Temporal-free port over the project head-state
// aggregate (projectStateAccess.md §2) — is now GENERATED into contract.gen.go
// from the projectStateAccess `.serviceContracts` entry in .aiarch/state/project.json
// (schema-first: the PORT + domain model types are
// regenerated, but the persistence codec stays HAND-WRITTEN here,
// the canonical source of truth). Its 8 atomic verbs take rc fwra.Context first
// (carrying ctx + idempotency key). Every write verb honours optimistic
// concurrency (expectedVersion → fwra.Conflict on a stale value) AND idempotency
// (rc.IdempotencyKey deduped in a ledger; a retry collapses to the committed
// version). The verbs record facts; they do NOT re-decide whether a transition is
// allowed (the Manager's gate) nor whether the typed model is semantically valid
// (artifactValidationEngine).

// Error is the shared ResourceAccess error model (framework-go), re-exported as
// an alias so this component's contract reads in its own terms while every RA
// component shares one fixed enum. Construct with fwra.New / fwra.Wrap using the
// shared kinds (fwra.NotFound, fwra.Conflict, fwra.Transient, fwra.Infrastructure,
// fwra.ContractMisuse).
type Error = fwra.Error

// ---------------------------------------------------------------------------
// activityExecutionAccess — the FIFTH contract facet (stage 3, task 3).
//
// One component, one package, one git substrate, one mutation funnel: this is a
// CONTRACT fold, not a new component, because the ratified facet doctrine says
// facets are contracts (see the project-state-access component's own
// `encapsulates`). It is the one staging -> review -> commit verb family for every
// activity, and the owner of the two append-only per-activity ledgers.
//
// The activity-scoped verbs of the facets it absorbed are deleted (dct Plan 4,
// spec §11 A5); gitActivityStatusAccess and designSessionAccess keep only the ops
// with live callers (see their contract notes).
//
// NO SEPARATE COMMIT LANE. Spec §5.3 asks for a project-scoped serialized lane
// ({projectId}:statewrite); it is deliberately NOT built, because
// applyMutationOnBranchFiles already is one — it fetches the branch tip fresh on
// every call, probes the idempotency ledger BEFORE the version guard, and commits
// project.json plus the dedup record in ONE git commit CAS'd against the observed
// base, so git's ref update is the cross-process gate on both substrates. A CAS loss
// surfaces as fwra.Conflict, which is Temporal-retryable, and the workflow already
// carries the re-read -> re-apply loop. A second durable singleton per project is
// exactly the shape the pump-singular-per-project fix had to clean up. Per-activity
// Version (task 4) is an additional in-document guard INSIDE the transition, not a
// lane; {projectId}:statewrite is earmarked for stage 4, where the parallel pump
// actually raises contention.
// ---------------------------------------------------------------------------

// activityExecutionAccess serves the facet over the same *GitStore the other four
// facets use. It is an ADAPTER rather than a set of methods on *GitStore for a
// mechanical reason as much as a design one: two of the twelve verbs
// (RecordOperatorNote, AcknowledgeStaleBasis) carry names *GitStore already
// declares with different signatures, and Go admits one method per name. The
// designSessionAccess facet is served the same way, for the same reason.
type activityExecutionAccess struct {
	store  *GitStore
	minter CredentialMinter
}

var _ ActivityExecutionAccess = (*activityExecutionAccess)(nil)

// NewActivityExecutionAccess wraps a git-backed base. A base that is not one is a
// wiring error, caught here at construction rather than at the first write.
func NewActivityExecutionAccess(base ProjectStateAccess) ActivityExecutionAccess {
	a, ok := base.(*projectStateGitAdapter)
	if !ok {
		panic("projectstate.NewActivityExecutionAccess: base is not a git-backed projectStateAccess")
	}
	return &activityExecutionAccess{store: a.store, minter: a.minter}
}

// NewGitLocalActivityExecutionAccess builds the LOCAL git activityExecutionAccess
// port (composegen variant token GitLocal), over its OWN *GitStore addressing the
// same repo — the same shape the other three secondary facets' constructors use.
func NewGitLocalActivityExecutionAccess(repoURL string) ActivityExecutionAccess {
	return NewActivityExecutionAccess(NewGitLocalProjectStateAccess(repoURL))
}

// NewGitHubActivityExecutionAccess builds the CLOUD git activityExecutionAccess port
// (composegen variant token GitHub).
func NewGitHubActivityExecutionAccess(webHost, account string, catalog ProjectCatalog, minter CredentialMinter) (ActivityExecutionAccess, error) {
	psa, err := NewGitHubProjectStateAccess(webHost, account, catalog, minter)
	if err != nil {
		return nil, err
	}
	return NewActivityExecutionAccess(psa), nil
}

// execMisuse is the facet's ContractMisuse constructor. `required` in the contract
// schema dialect is PRESENCE-only (2026-08-13 strictness ruling), so every
// non-emptiness rule below lives here, in the implementation, and never in a
// minLength the generator would not enforce anyway.
func execMisuse(op, detail string) error {
	return fwra.New(fwra.ContractMisuse, "projectstate."+op+": "+detail)
}

// NoActivityVersionExpectation is the "I have not read this row" posture. It is NOT a
// loophole: OpenActivity may BIRTH the row, a tool or migration that writes history it
// never read has no number to assert, and the pump's blocked verdict fails — and usually
// births, through RecordActivityOutcome — a row no child holds. Every CHILD-workflow caller
// holds the row — it comes back on the readProject the child already makes — so every
// child caller passes a real number, and a stale one is refused.
//
// Stage 4a armed this. Before it the guard compared a fabricated zero: the twelve verbs
// carried the PROJECT version alone, nothing in a workflow read a row's own version, and
// a parameter no caller could fill would have been a guard that only ever compared a
// number it invented. The callers can fill it now, and this is what the two that
// genuinely cannot pass.
const NoActivityVersionExpectation int64 = 0

// withActivityVersion wraps a narrow activity transition in the per-activity optimistic
// check. It is the ONLY optimistic check a row write carries (FIX-006): the row verbs go
// through applyRowMutation, which asserts no project version — the project-level guard
// (loadAggregateForMutation, STEP 3) stays on the whole-document conditional writes — and
// applies the transition at the tip it reads inside the project's write queue. That is
// what makes "two children writing DIFFERENT activities never contend" true: before it the
// project guard in front of this one made every sibling write stale the next. Two writers
// on the SAME activity still cannot interleave, because this check is per row.
//
// A mismatch is fwra.Conflict naming BOTH versions — the same class the git ref-CAS loss
// carries, because it is the same "someone already moved this" the caller resolves by
// re-reading. The counter advances only on a transition that APPLIED: a refused one
// leaves the row exactly as it found it, version included, so a retry of the refusal
// reports the same numbers.
func withActivityVersion(op, activityID string, expected int64, apply func(*ActivityExecution) error) func(*Project) error {
	return func(p *Project) error {
		cs, ok := p.ActivityExecution[activityID]
		if !ok {
			return fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.%s: no activity row for %s — open the activity first", op, activityID))
		}
		if err := activityVersionMismatch(op, activityID, expected, cs.Version); err != nil {
			return err
		}
		if err := apply(&cs); err != nil {
			return err
		}
		cs.Version++
		p.ActivityExecution[activityID] = cs
		return nil
	}
}

// activityVersionMismatch is the comparison itself, shared by every writer that makes it:
// the Conflict a held version that is no longer the row's deserves, or nil when the
// expectation is honoured. Holding NO expectation honours every row — see
// NoActivityVersionExpectation for who is entitled to that posture.
func activityVersionMismatch(op, activityID string, expected, actual int64) error {
	if expected == NoActivityVersionExpectation || expected == actual {
		return nil
	}
	return fwra.New(fwra.Conflict, fmt.Sprintf(
		"projectstate.%s: activity %s is at version %d, not the expected %d; re-read the activity and re-apply",
		op, activityID, actual, expected))
}

// guardActivityVersion is the same check for the two verbs that cannot run inside
// withActivityVersion: OpenActivity, which may BIRTH the row, and AcknowledgeStaleBasis,
// which writes the SLOT and so has no row transition to wrap.
//
// An ABSENT row admits only NoActivityVersionExpectation. A caller holding a number for a
// row this store does not have is as stale as one holding the wrong number — it read that
// version somewhere this write is not going — and it is a Conflict rather than a NotFound
// because the resolution is the same re-read, not a hunt for a missing activity.
func guardActivityVersion(op string, p *Project, activityID string, expected int64) error {
	cs, ok := p.ActivityExecution[activityID]
	if !ok {
		if expected == NoActivityVersionExpectation {
			return nil
		}
		return fwra.New(fwra.Conflict, fmt.Sprintf(
			"projectstate.%s: activity %s has no row to be at version %d; re-read the activity and re-apply",
			op, activityID, expected))
	}
	return activityVersionMismatch(op, activityID, expected, cs.Version)
}

// onActivity is the shared shape of every mutating verb on this facet: guard the
// activity id, then run a transition against the EXISTING row for it under the
// per-activity version check. A verb that may birth the row (only OpenActivity) does not
// use it.
func (a *activityExecutionAccess) onActivity(
	rc fwra.Context, op string, projectID ProjectID, expectedActivityVersion int64,
	activityID string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey,
	mutate func(cs *ActivityExecution) error,
) (Version, error) {
	if activityID == "" {
		return 0, execMisuse(op, "empty activityID")
	}
	return a.store.applyRowMutation(rc.Context, op, projectID, cred, idempotencyKey,
		withActivityVersion(op, activityID, expectedActivityVersion, mutate))
}

// roundPtr finds the round roundID on cs, or says which one it could not find.
func roundPtr(cs *ActivityExecution, op, roundID string) (*ReviewRound, error) {
	if roundID == "" {
		return nil, execMisuse(op, "empty roundID")
	}
	for i := range cs.Reviews {
		if cs.Reviews[i].RoundID == roundID {
			return &cs.Reviews[i], nil
		}
	}
	return nil, fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.%s: no review round %s on %s", op, roundID, cs.ActivityID))
}

// LifecyclePinSuperseded is one entry of ActivityExecution.PinHistory: a pin the row held
// until SupersededAt, when a re-open after a requeue re-pinned it.
type LifecyclePinSuperseded struct {
	Pin          LifecyclePin `json:"pin"`
	SupersededAt time.Time    `json:"supersededAt"`
}

// reopenPinDecision is what OpenActivity decides about the lifecycle pin of the row it is
// opening. It is a sealed sum so a new outcome cannot be added without every switch
// naming it; decideReopenPin is the one pure function that produces it.
//
//sumtype:decl
type reopenPinDecision interface {
	isReopenPinDecision()
}

// pinBirth: the row has no pin yet; stamp the one offered.
type pinBirth struct{}

// pinKeep: the offered pin equals the held one; nothing changes.
type pinKeep struct{}

// pinRepin: the row was re-armed by a requeue and its ledgers fit the new lifecycle's DAG;
// replace From with To and record From in the history.
type pinRepin struct{ From, To LifecyclePin }

// pinRefuse: the pin cannot change. Missing is non-empty when the cause is a ledgered task
// absent from the new DAG (a Conflict: the state is wrong); otherwise the pin change itself
// is the misuse (a live row, or a lifecycle type change) and Reason says which.
type pinRefuse struct {
	From, To LifecyclePin
	Missing  []string
	Reason   string
}

func (pinBirth) isReopenPinDecision()  {}
func (pinKeep) isReopenPinDecision()   {}
func (pinRepin) isReopenPinDecision()  {}
func (pinRefuse) isReopenPinDecision() {}

// decideReopenPin is the pin rule of OpenActivity, pure. The pin is write-once while the
// row is LIVE (StartedAt set): a method-assets release landing mid-flight must not re-shape
// a running walk. A row that is NOT live and already pinned was re-armed by a requeue
// (reopenTerminalRow clears StartedAt), and may be re-pinned to the new release provided the
// lifecycle type is unchanged and every task its attempt ledger and review rounds reference
// still exists in the new lifecycle's task DAG.
func decideReopenPin(cs ActivityExecution, pin LifecyclePin) reopenPinDecision {
	if cs.Pin == nil {
		return pinBirth{}
	}
	held := *cs.Pin
	if held == pin {
		return pinKeep{}
	}
	if cs.StartedAt != nil {
		return pinRefuse{From: held, To: pin, Reason: "the row is live and its pin is write-once while live; the ledger was written under the first"}
	}
	if held.TypeKey != pin.TypeKey {
		return pinRefuse{From: held, To: pin, Reason: "a lifecycle type change is never a re-pin"}
	}
	lc, ok := methodassets.LifecycleFor(pin.TypeKey)
	if !ok {
		return pinRefuse{From: held, To: pin, Reason: fmt.Sprintf("method-assets has no lifecycle %q to re-pin to", pin.TypeKey)}
	}
	known := make(map[string]bool, len(lc.Tasks))
	for _, t := range lc.Tasks {
		known[t.ID] = true
	}
	seen := map[string]bool{}
	var missing []string
	note := func(id string) {
		if id != "" && !known[id] && !seen[id] {
			seen[id] = true
			missing = append(missing, id)
		}
	}
	for _, at := range cs.Attempts {
		note(string(at.Task))
	}
	for _, r := range cs.Reviews {
		note(string(r.TaskID))
		note(string(r.Reviews))
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return pinRefuse{From: held, To: pin, Missing: missing}
	}
	return pinRepin{From: held, To: pin}
}

// applyReopenPin carries out decideReopenPin's verdict on cs, exhaustively.
func applyReopenPin(cs *ActivityExecution, activityID string, pin LifecyclePin, now time.Time) error {
	switch d := decideReopenPin(*cs, pin).(type) {
	case pinBirth:
		held := pin
		cs.Pin = &held
	case pinKeep:
	case pinRepin:
		cs.PinHistory = append(cs.PinHistory, LifecyclePinSuperseded{Pin: d.From, SupersededAt: now})
		to := d.To
		cs.Pin = &to
	case pinRefuse:
		if len(d.Missing) > 0 {
			return fwra.New(fwra.Conflict, fmt.Sprintf(
				"projectstate.OpenActivity: activity %s cannot be re-pinned from %s@%s to %s@%s: its ledger references tasks absent from the new lifecycle: %s",
				activityID, d.From.TypeKey, d.From.AssetsVersion, d.To.TypeKey, d.To.AssetsVersion, strings.Join(d.Missing, ", ")))
		}
		return execMisuse("OpenActivity", fmt.Sprintf(
			"activity %s is pinned to lifecycle %s@%s and cannot be re-pinned to %s@%s: %s",
			activityID, d.From.TypeKey, d.From.AssetsVersion, d.To.TypeKey, d.To.AssetsVersion, d.Reason))
	}
	return nil
}

// OpenActivity is the fold of RecordActivityStarted and the first RecordPhaseStarted:
// it births the row, stamps the (type, variant) pair the dispatcher classified, seeds
// the phase set from THAT pair — leaving Type zero seeded the service profile for
// every activity once, and earned value silently diverged from the lifecycle the
// workflow actually walks — and pins the lifecycle the task DAG was resolved against.
//
// The pin is not decoration: without it a method-assets release landing mid-flight
// re-shapes an activity that is already running, and the ledger below would be read
// against a DAG it was never written under. So it is WRITE-ONCE while the row is LIVE
// (StartedAt set). It is re-pinnable exactly once per re-arm: a row a requeue has re-armed
// (StartedAt clear) opened under a different release is re-pinned if its ledgers fit the new
// lifecycle's task DAG, and the superseded pin is appended to PinHistory in the same
// transition. A ledgered task missing from the new DAG is a Conflict naming the task ids
// and both pins; a lifecycle TYPE change is never re-pinned. See decideReopenPin.
func (a *activityExecutionAccess) OpenActivity(rc fwra.Context, projectID ProjectID, expectedActivityVersion int64, activityID string, typ ActivityType, variant TestingVariant, pin LifecyclePin, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	switch {
	case activityID == "":
		return 0, execMisuse("OpenActivity", "empty activityID")
	case pin.TypeKey == "":
		return 0, execMisuse("OpenActivity", "empty lifecycle pin typeKey — an activity opened against no lifecycle has no task DAG")
	case pin.AssetsVersion == "":
		return 0, execMisuse("OpenActivity", "empty lifecycle pin assetsVersion")
	}
	now := a.store.now()
	return a.store.applyRowMutation(rc.Context, "OpenActivity", projectID, cred, idempotencyKey, func(p *Project) error {
		// The per-activity CAS, spelled out here rather than delegated to
		// withActivityVersion, because this is the ONE verb that may birth the row and so
		// the one that has to say what an expectation means when there is nothing to
		// compare against yet. A BIRTH takes NoActivityVersionExpectation and nothing
		// else: a caller claiming to hold version n of a row this store does not have is
		// as stale as one holding the wrong n. A RE-OPEN of a live row is checked exactly as
		// every other transition is.
		//
		// This guard does NOT keep two children from both birthing the activity (it used to
		// say it did, before and after FIX-006 alike): a second birth with
		// NoActivityVersionExpectation honours any row and lands as a no-op re-open. One
		// child per activity is the Temporal workflow-id singleton's job
		// (deliveryActivityWorkflowID, adopted on a refused start), not this store's.
		if err := guardActivityVersion("OpenActivity", p, activityID, expectedActivityVersion); err != nil {
			return err
		}
		var refused error
		upsertActivityExecution(p, activityID, func(cs *ActivityExecution) {
			// TERMINAL IS TERMINAL. A row that has already exited carries two ledgers that
			// are the record of a FINISHED activity; re-opening it in place would leave
			// Running and Done the same row with nothing saying which came first, and the
			// completion stamp RecordActivityOutcome wrote would now describe a run that is
			// notionally still going. RecordActivityOutcome protects the first terminal fact
			// by never overwriting CompletedAt; that write-once rule cannot be honoured here
			// by keeping the old value and reporting success, because the caller would be
			// told it re-opened an activity it did not. So this refuses, matching the
			// facet's own explicit terminality precedent (DecideReviewRound).
			//
			// A REQUEUE IS THE ONE THING THAT RE-ARMS THE ROW, and it is NOT this verb:
			// RecordOperatorNote{Kind: NoteRequeue} clears the four head facts first
			// (reopenTerminalRow), after which this refusal no longer applies because the row
			// is no longer terminal. That ordering is the whole design — the operator's reason
			// and the re-arm land in ONE transition, so there is no window in which a re-armed
			// activity has nobody's name on it — and it is why this comment must not say a
			// requeue mints a new execution: it does not, and it has not since the re-open
			// landed. The ledgers below are KEPT across a requeue, which is what lets the
			// re-run seed its passed tasks instead of re-doing them.
			//
			// completedNotLanded IS AN EXIT TOO (stage 4b3 Task 9), and this test is an `if`
			// rather than a `switch`, so gochecksumtype could not name it: the new member would
			// have slipped past and let a birth resurrect a row that had plainly terminated. It
			// is the same three-member set reopenTerminalRow switches on, and it must stay that
			// way — the refusal here and the re-arm there are the two halves of one rule.
			if exited := CoarsePhaseFor(*cs, nil); exited == ActivityConstructionDone ||
				exited == ActivityConstructionFailed || exited == ActivityConstructionCompletedNotLanded {
				refused = fwra.New(fwra.Conflict, fmt.Sprintf(
					"projectstate.OpenActivity: activity %s already exited (%v); a finished activity is not re-opened in place", activityID, exited))
				return
			}
			// The pin is WRITE-ONCE while the row is live, for the same reason StartedAt is:
			// it names the lifecycle the ledger below was written under. Across a requeue
			// re-arm it may move, but only through decideReopenPin's checked, recorded
			// re-pin — never by quietly retro-dating the ledger.
			if err := applyReopenPin(cs, activityID, pin, now); err != nil {
				refused = err
				return
			}
			// TYPE AND VARIANT ARE WRITE-ONCE, for the same reason the pin is. The row's
			// Type is what ResolveConstructionRow resolves every read-time derivation
			// against — the lifecycle profile, the phase set, earned value — so a re-open
			// that quietly re-typed it would retro-date every attempt and round already
			// recorded to a DAG they were never written under. That write-once rule cannot
			// be honoured here by keeping the old value and reporting success: the caller
			// would be told it opened the activity it asked for. So this refuses, exactly
			// as the pin does.
			//
			// StartedAt (not the pin, and not a non-zero Type) is the "this row is LIVE
			// rather than being birthed" test, the same one the stamp below uses: a BIRTH
			// leaves it nil and writes both fields, and ActivityTypeService is the zero
			// value, so a row born as a service is indistinguishable from an untyped one by
			// Type alone. A row the RETIRED rail started (RecordActivityStarted stamps the
			// same classified pair and the same StartedAt) therefore re-opens as the no-op
			// it is, and the design rails' per-kind re-open of one prefix activity —
			// requirements across mission/glossary/…, always the same (typ, variant) — is
			// untouched.
			//
			// A genuine re-classification is an amendment to the committed activity list
			// followed by a NEW execution, not a re-open of the old one.
			if cs.StartedAt != nil && (cs.Type != typ || cs.Variant != variant) {
				refused = execMisuse("OpenActivity", fmt.Sprintf(
					"activity %s is open as %s/%s and cannot be re-opened as %s/%s; the ledger below it was written under the first",
					activityID, cs.Type, cs.Variant, typ, variant))
				return
			}
			cs.Type = typ
			cs.Variant = variant
			// StartedAt IS "running" now that no roll-up is stored: write-once, so a
			// re-open of a live activity resumes it rather than re-dating it.
			if cs.StartedAt == nil {
				t := now
				cs.StartedAt = &t
			}
		})
		return refused
	})
}

// StageTaskOutput writes one task's output where the reviewer will read it. The
// envelope IS the output: staging decodes it and runs the same artifact-staging
// transition the design rail has always run, on the same branch.
//
// An EMPTY envelope is refused rather than accepted as a version bump that records
// nothing. Construction's own output is a commit the agent pushes to the activity
// branch, not a model this store holds; it is cited through RecordAttemptOutcome's
// evidence ref, which is where a reader can actually follow it.
//
// It is the ONE verb on the facet that asserts NO per-activity version, and the parameter
// is blank here to say so out loud rather than by omission: the write lands on the
// session BRANCH (stageArtifactForReviewOnBranch), while the row and its counter live on
// main, so a main-row version compared inside a branch write would be a guard over two
// different documents. Its signature keeps the parameter so the facet's row-version slot
// stays where every sibling has it.
//
// IT KEEPS expectedVersion, AND ITS SIBLINGS DO NOT (FIX-006). The other eight mutators are
// row writes and assert no project version; this one is a CONDITIONAL whole-document write
// on the session branch (stageArtifactForReviewOnBranch), and its expectedVersion is live.
// The facet's signatures stop being uniform because the verbs are not the same kind of
// write.
func (a *activityExecutionAccess) StageTaskOutput(rc fwra.Context, projectID ProjectID, expectedVersion Version, _ int64, activityID string, taskID string, branch string, model ModelEnvelope, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (StagedRef, error) {
	switch {
	case activityID == "":
		return StagedRef{}, execMisuse("StageTaskOutput", "empty activityID")
	case taskID == "":
		return StagedRef{}, execMisuse("StageTaskOutput", "empty taskID")
	case !model.HasModel():
		return StagedRef{}, execMisuse("StageTaskOutput", "empty model envelope — there is nothing to stage (construction's output is staged on the branch and cited as attempt evidence)")
	}
	decoded, err := requireStagedModel("StageTaskOutput", model)
	if err != nil {
		return StagedRef{}, err
	}
	v, err := a.store.stageArtifactForReviewOnBranch(rc.Context, projectID, expectedVersion, branch, decoded, cred, idempotencyKey)
	if err != nil {
		return StagedRef{}, err
	}
	return StagedRef{ActivityID: activityID, TaskID: taskID, Branch: branch, Version: v}, nil
}

// RecordAttemptOutcome appends one execution of one lifecycle task to the
// append-only attempt ledger, or resolves the pending attempt that id already names.
//
// One id names one attempt: a first call opens it (typically pending), a later call
// under a DIFFERENT idempotency key resolves it in place, and a call that would give
// an already-resolved attempt a different terminal is refused. The dedup ledger
// covers the RETRY; this rule covers the RE-ISSUE, and the ledger needs both.
//
// A `testing` PASS on a row whose lifecycle binds a test plan must cite the CheckRun the
// testing gate judged (EvidenceCheckRun with the run id), or it is refused: T4 says that task
// passes only on a qualifying run, and a pass citing none is one no reader would count
// (QualifiedAttempts). The row's own classified type decides, as it decides every other
// reading of the row.
func (a *activityExecutionAccess) RecordAttemptOutcome(rc fwra.Context, projectID ProjectID, expectedActivityVersion int64, activityID string, attempt TaskAttemptInput, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	switch {
	case attempt.AttemptID == "":
		return 0, execMisuse("RecordAttemptOutcome", "empty attemptId")
	case attempt.TaskID == "":
		return 0, execMisuse("RecordAttemptOutcome", "empty taskId")
	case attempt.Attempt < 1:
		return 0, execMisuse("RecordAttemptOutcome", "attempt number must be 1-based")
	}
	now := a.store.now()
	return a.onActivity(rc, "RecordAttemptOutcome", projectID, expectedActivityVersion, activityID, cred, idempotencyKey, func(cs *ActivityExecution) error {
		if attempt.TaskID == TaskTesting && attempt.Outcome == OutcomePassed && testsScenarios(ProfileFor(cs.Type, cs.Variant)) &&
			!testingPassCitesRun(TaskAttempt{Evidence: EvidenceRef{Kind: attempt.EvidenceKind, Ref: attempt.EvidenceRef}}) {
			return execMisuse("RecordAttemptOutcome", fmt.Sprintf(
				"attempt %s passes the testing task of %s without citing a check run (evidenceKind %q, evidenceRef %q); the testing task passes only on a qualifying integration CheckRun, cited as evidenceKind %q with the run id (spec §1 T4)",
				attempt.AttemptID, activityID, attempt.EvidenceKind, attempt.EvidenceRef, EvidenceCheckRun))
		}
		for i := range cs.Attempts {
			held := &cs.Attempts[i]
			if held.AttemptID != attempt.AttemptID {
				continue
			}
			if held.Outcome == attempt.Outcome {
				return nil // replay of what is already recorded
			}
			if held.Outcome != OutcomePending {
				return execMisuse("RecordAttemptOutcome", fmt.Sprintf(
					"attempt %s is already resolved %q and cannot be re-resolved %q; one id names one attempt", held.AttemptID, held.Outcome, attempt.Outcome))
			}
			resolveHeldAttempt(held, attempt, now)
			return nil
		}
		fresh := TaskAttempt{
			AttemptID:  attempt.AttemptID,
			Task:       attempt.TaskID,
			Phase:      PhaseForTask(attempt.TaskID),
			Attempt:    int(attempt.Attempt),
			Actor:      attempt.Actor,
			Outcome:    attempt.Outcome,
			Evidence:   EvidenceRef{Kind: attempt.EvidenceKind, Ref: attempt.EvidenceRef},
			Detail:     attempt.Detail,
			Cause:      attempt.Cause,
			Provenance: AttemptProvenance{Origin: OriginObserved, GeneratedAt: &now},
		}
		if attempt.BaseSHA != nil {
			fresh.BaseSHA = *attempt.BaseSHA
		}
		t := now
		fresh.StartedAt = &t
		if attempt.Outcome != OutcomePending {
			fresh.EndedAt = &t
		}
		cs.Attempts = append(cs.Attempts, fresh)
		return nil
	})
}

// resolveHeldAttempt resolves a pending attempt the ledger holds with what the resolve states.
func resolveHeldAttempt(held *TaskAttempt, attempt TaskAttemptInput, now time.Time) {
	held.Outcome = attempt.Outcome
	held.Evidence = EvidenceRef{Kind: attempt.EvidenceKind, Ref: attempt.EvidenceRef}
	// The resolve carries the detail, and an EMPTY one does not erase what the
	// open recorded: the pending attempt is opened before the work runs and can
	// have nothing to say, while the resolve is the call that knows.
	if attempt.Detail != "" {
		held.Detail = attempt.Detail
	}
	if attempt.Cause != nil {
		held.Cause = attempt.Cause
	}
	// The base is write-once: the resolve sets it when the open could not know it, and
	// never moves one already held.
	if held.BaseSHA == "" && attempt.BaseSHA != nil {
		held.BaseSHA = *attempt.BaseSHA
	}
	t := now
	held.EndedAt = &t
}

// OpenReviewRound appends a round to the append-only review ledger. Opening the SAME
// round id twice opens ONE round — the property the whole ledger rests on, because
// Temporal retries an activity and an append that is not idempotent doubles the
// history it exists to record.
func (a *activityExecutionAccess) OpenReviewRound(rc fwra.Context, projectID ProjectID, expectedActivityVersion int64, activityID string, round ReviewRoundInput, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	switch {
	case round.RoundID == "":
		return 0, execMisuse("OpenReviewRound", "empty roundId")
	case round.TaskID == "":
		return 0, execMisuse("OpenReviewRound", "empty taskId")
	case round.Reviews == "":
		return 0, execMisuse("OpenReviewRound", "empty reviews — a round that judges no task judges nothing")
	case round.Round < 1:
		return 0, execMisuse("OpenReviewRound", "round number must be 1-based")
	case round.SubjectRef.Ref == "":
		return 0, execMisuse("OpenReviewRound", "empty subjectRef — a verdict on no subject cites nothing")
	}
	now := a.store.now()
	// Copied, not aliased, for the same reason the roster below is cloned: the caller keeps
	// its own pointer, and a stored row must not change because the caller's copy did.
	var kind *ArtifactKind
	if round.ArtifactKind != nil {
		k := *round.ArtifactKind
		kind = &k
	}
	return a.onActivity(rc, "OpenReviewRound", projectID, expectedActivityVersion, activityID, cred, idempotencyKey, func(cs *ActivityExecution) error {
		for i := range cs.Reviews {
			if cs.Reviews[i].RoundID != round.RoundID {
				continue
			}
			// The kind is WRITE-ONCE with the round, like every other identity fact on it: a
			// round is opened once per (task, kind, n) and re-opening the same RoundID opens
			// ONE round, so a second open carrying a different kind is the caller
			// contradicting itself about what this round judges.
			//
			// The one-sided cases are not contradictions. A held round with NO kind is either
			// a construction round or one written before the field existed, and a caller that
			// now names the kind heals it in place rather than being refused — the ledger
			// gains a fact it was missing. A caller that names none leaves the held kind
			// alone: absence is not a claim.
			held := cs.Reviews[i].ArtifactKind
			switch {
			case kind == nil:
			case held == nil:
				cs.Reviews[i].ArtifactKind = kind
			case *held != *kind:
				return execMisuse("OpenReviewRound", fmt.Sprintf(
					"round %s already judges %s and cannot be re-opened judging %s", round.RoundID, *held, *kind))
			}
			return nil // already open: a no-op success, not a second round
		}
		opened := now
		cs.Reviews = append(cs.Reviews, ReviewRound{
			RoundID:      round.RoundID,
			TaskID:       round.TaskID,
			Reviews:      round.Reviews,
			ArtifactKind: kind,
			Round:        round.Round,
			SubjectRef:   round.SubjectRef,
			Reviewers:    slices.Clone(round.Reviewers),
			Outcome:      RoundPending,
			OpenedAt:     opened.UTC().Format(time.RFC3339),
			// A live write is OBSERVED. The migration tool stamps backfilled (and must name
			// its basis) so a reconstructed round can never be read as a recorded one.
			Provenance: AttemptProvenance{Origin: OriginObserved, GeneratedAt: &opened},
		})
		return nil
	})
}

// AppendReviewVerdict lands one reviewer's judgement AND the comments it cites in ONE
// commit. A crash between the two would leave a round whose verdict cites comments
// nobody can read, which is worse than either write failing.
//
// The comments ride ApplyReviewBatch — the same append + reply normaliser the
// artifact ledger uses, reused verbatim so the two ledgers can never disagree about
// what a batch IS. A decided round takes no further verdicts.
func (a *activityExecutionAccess) AppendReviewVerdict(rc fwra.Context, projectID ProjectID, expectedActivityVersion int64, activityID string, roundID string, verdict ReviewVerdict, comments []ReviewComment, replies []ReviewReply, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	switch {
	case verdict.ReviewerRole == "":
		return 0, execMisuse("AppendReviewVerdict", "empty reviewerRole")
	case verdict.Actor == "":
		return 0, execMisuse("AppendReviewVerdict", "empty actor")
	case verdict.AttemptID == "":
		return 0, execMisuse("AppendReviewVerdict", "empty attemptId — a verdict that names no attempt cannot be joined back to what it judged")
	}
	if err := validateVerdictKind(verdict.Verdict); err != nil {
		return 0, err
	}
	now := a.store.now()
	return a.onActivity(rc, "AppendReviewVerdict", projectID, expectedActivityVersion, activityID, cred, idempotencyKey, func(cs *ActivityExecution) error {
		r, err := roundPtr(cs, "AppendReviewVerdict", roundID)
		if err != nil {
			return err
		}
		if r.Outcome != RoundPending {
			return fwra.New(fwra.Conflict, fmt.Sprintf(
				"projectstate.AppendReviewVerdict: round %s is already decided %q; a decided round is terminal", roundID, r.Outcome))
		}
		stamped := verdict
		stamped.At = now.UTC().Format(time.RFC3339)
		if !reviewVerdictPresent(r.Verdicts, stamped) {
			r.Verdicts = append(r.Verdicts, stamped)
		}
		thread, err := applyRoundReviewBatch(r.Thread, r.Round, comments, replies)
		if err != nil {
			return err
		}
		r.Thread = thread
		return nil
	})
}

// applyRoundReviewBatch is ApplyReviewBatch for a ROUND's thread.
//
// It exists because the artifact ledger's appendReviewComments mints its ids from the
// batch's own index — r<round>c<i+1> — and SKIPS an id already present. One reviewer per
// round, one batch per round, that is correct and idempotent. A round has a ROSTER: when a
// second reviewer appends their first comment to the same round, its minted id collides
// with the first reviewer's r1c1, the skip fires, and the comment is silently DROPPED. A
// review ledger that loses a required reviewer's only comment is worse than no ledger, so
// the round mints from the thread it is appending to, not from the batch.
//
// Idempotency moves with it: the artifact path leans on the minted id to dedup a re-issue,
// which this cannot do (the id now depends on where the comment lands). So a re-issue is
// caught on CONTENT instead — same author, same anchor, same text — BEFORE anything is
// minted, which is the stronger key anyway: it converges whether or not the caller re-uses
// an idempotency key, and it is what makes a Temporal retry of the same batch a no-op.
//
// Replies and the closing normalize are the artifact ledger's own, reused verbatim: the
// utterance rules and the answered/reopened derivation must never differ between the two
// ledgers, and the way to guarantee that is to call the same code.
func applyRoundReviewBatch(thread []ReviewComment, round int64, comments []ReviewComment, replies []ReviewReply) ([]ReviewComment, error) {
	for _, c := range comments {
		if roundCommentPresent(thread, c) {
			continue
		}
		thread = append(thread, ReviewComment{
			// Deterministic given the thread it lands on, and unique across the round: the
			// index only ever grows, and the id carries the round with it.
			ID:         reviewCommentID(round, len(thread)),
			Anchor:     c.Anchor,
			AnchorText: c.AnchorText,
			Text:       c.Text,
			AuthorRole: c.AuthorRole,
			Round:      round,
			Status:     ReviewCommentOpen,
			// Born with an EMPTY reply list, not a nil one: the contract's ReviewComment
			// requires "replies" as an array, and nil encodes as JSON null.
			Replies:   []ReviewCommentReply{},
			Type:      c.Type,
			Addressee: c.Addressee,
		})
	}
	for _, r := range replies {
		if reviewReplyPresent(thread, r) {
			continue
		}
		var err error
		if thread, err = appendReviewReply(thread, r.CommentID, r.AuthorRole, r.Text, r.At); err != nil {
			return nil, err
		}
	}
	return normalizeReviewThread(thread), nil
}

// roundCommentPresent identifies a round comment by WHO wrote it, WHERE, and WHAT — the
// content key a re-issue converges on, since the minted id is not available to the caller.
func roundCommentPresent(thread []ReviewComment, c ReviewComment) bool {
	for _, held := range thread {
		if held.AuthorRole == c.AuthorRole && held.Anchor == c.Anchor && held.Text == c.Text {
			return true
		}
	}
	return false
}

// validateVerdictKind is exhaustive over the closed vocabulary with NO default arm: the
// trailing return is the out-of-vocabulary catch, so adding a member without naming it
// here is a gate failure rather than a value that quietly validates.
func validateVerdictKind(v VerdictKind) error {
	switch v {
	case VerdictApprove, VerdictSendBack, VerdictAbstain:
		return nil
	}
	return execMisuse("AppendReviewVerdict", fmt.Sprintf("unknown verdict %q", v))
}

// validateRoundDecision is validateVerdictKind's shape for the round's own vocabulary.
// Pending is named explicitly because it IS a member — it is just never a decision.
func validateRoundDecision(o ReviewRoundOutcome) error {
	switch o {
	case RoundPassed, RoundSentBack, RoundWithdrawn:
		return nil
	case RoundPending:
		return execMisuse("DecideReviewRound", "'pending' is the state a round is in before it is decided, never a decision")
	}
	return execMisuse("DecideReviewRound", fmt.Sprintf("unknown outcome %q", o))
}

// reviewVerdictPresent is AppendReviewVerdict's re-issue guard: a verdict is
// identified by who cast it, on what, and how — never by the idempotency key the
// caller happened to mint, so the clock the store stamps is excluded.
func reviewVerdictPresent(held []ReviewVerdict, v ReviewVerdict) bool {
	for _, h := range held {
		if h.ReviewerRole == v.ReviewerRole && h.Actor == v.Actor && h.Verdict == v.Verdict &&
			h.AttemptID == v.AttemptID && h.Summary == v.Summary {
			return true
		}
	}
	return false
}

// SetReviewCommentStatus walks the ROUND's thread with the artifact ledger's own
// vocabulary and its own legal transitions (applyReviewCommentStatus). Only the
// ledger it walks moved; the rules did not, and duplicating them here is how the two
// would drift.
func (a *activityExecutionAccess) SetReviewCommentStatus(rc fwra.Context, projectID ProjectID, expectedActivityVersion int64, activityID string, roundID string, commentID string, status string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	switch {
	case commentID == "":
		return 0, execMisuse("SetReviewCommentStatus", "empty commentID")
	case !validReviewCommentStatus(status):
		return 0, execMisuse("SetReviewCommentStatus", fmt.Sprintf("unknown status %q", status))
	}
	return a.onActivity(rc, "SetReviewCommentStatus", projectID, expectedActivityVersion, activityID, cred, idempotencyKey, func(cs *ActivityExecution) error {
		r, err := roundPtr(cs, "SetReviewCommentStatus", roundID)
		if err != nil {
			return err
		}
		thread, err := applyReviewCommentStatus(r.Thread, commentID, status)
		if err != nil {
			return err
		}
		r.Thread = thread
		return nil
	})
}

// DecideReviewRound stamps the round's outcome ONCE. It never rewrites a verdict or a
// comment: the round is the record of what the reviewers said, and the decision is a
// separate fact appended to it. A second, different decision is a Conflict — the same
// class a CAS loss carries, because it is the same kind of "someone already settled
// this" the caller must re-read to resolve.
func (a *activityExecutionAccess) DecideReviewRound(rc fwra.Context, projectID ProjectID, expectedActivityVersion int64, activityID string, roundID string, outcome ReviewRoundOutcome, decidedBy string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if decidedBy == "" {
		return 0, execMisuse("DecideReviewRound", "empty decidedBy")
	}
	if err := validateRoundDecision(outcome); err != nil {
		return 0, err
	}
	now := a.store.now()
	return a.onActivity(rc, "DecideReviewRound", projectID, expectedActivityVersion, activityID, cred, idempotencyKey, func(cs *ActivityExecution) error {
		r, err := roundPtr(cs, "DecideReviewRound", roundID)
		if err != nil {
			return err
		}
		if r.Outcome == outcome && r.DecidedBy == decidedBy {
			return nil // replay of the decision already recorded
		}
		if r.Outcome != RoundPending {
			return fwra.New(fwra.Conflict, fmt.Sprintf(
				"projectstate.DecideReviewRound: round %s is already decided %q by %s", roundID, r.Outcome, r.DecidedBy))
		}
		r.Outcome = outcome
		r.DecidedBy = decidedBy
		// Nanoseconds, as an attempt's EndedAt has: a resume asks which of the two came first, and
		// they are one write apart, so at whole seconds the attempt reads as the later.
		r.DecidedAt = now.UTC().Format(time.RFC3339Nano)
		return nil
	})
}

// RecordActivityOutcome is the fold of the two retired terminals: the ordinary exit
// and the failure. A non-zero reason IS the failure arm — the closed FailureReason
// vocabulary is what lets the console explain why an activity is no longer pending
// instead of leaving it stuck Running forever.
//
// A SECOND TERMINAL DOES NOT OVERWRITE THE FIRST, and THIS IS WHERE THE CONTRACT NOTE'S
// WRITE-ONCE PROMISE STOPS BEING A CLAIM (stage 4b3 Task 9). The facet's note has said
// StartedAt/CompletedAt/FailureReason/FailureDetail are write-once since stage 3, and
// measured, only CompletedAt was guarded — stampExit no-ops when it is already set, while
// this verb assigned the other two unconditionally. So "a second terminal cannot overwrite
// the first" was true of one field out of four. Both rules below make it true of the rest,
// and each is mutation-checked.
//
// FIRST WRITE WINS, AND THE VERB STILL SUCCEEDS. The second value is dropped rather than
// refused with an error, because every caller is a Temporal workflow whose retry must be
// able to land on an already-written row without failing an activity that did its work —
// which is exactly the shape stampExit already had, and is why the row's own doc calls
// these facts write-once rather than single-call.
func (a *activityExecutionAccess) RecordActivityOutcome(rc fwra.Context, projectID ProjectID, expectedActivityVersion int64, activityID string, outcome ActivityOutcome, reason FailureReason, detail string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if outcome == ActivityOutcomeUnknown && reason == FailureReasonUnknown {
		return 0, execMisuse("RecordActivityOutcome", "neither an outcome nor a failure reason — an activity does not exit for no stated cause")
	}
	now := a.store.now()
	if activityID == "" {
		return 0, execMisuse("RecordActivityOutcome", "empty activityID")
	}
	transition := func(cs *ActivityExecution) error {
		// THE BROKEN MERGE TAIL. The row already holds a NON-FAILURE terminal, so the walk
		// COMPLETED ITS WORK; what failed is the tail that had to land it. Recording
		// VarianceExhausted over that would destroy a fact the walk genuinely established,
		// which is the rule 4b2 ruled on the lease when it split markFinished from
		// releaseLease: a fact may only be asserted by whoever established it.
		//
		// So the honest statement — "completed its work and failed to land it" — gets its own
		// field, and the operator's red node is DERIVED from it (CoarsePhaseFor's
		// completedNotLanded), never stored. Derived-not-stored is spec 5.3's own rule.
		//
		// Outcome, CompletedAt, FailureReason and FailureDetail are left EXACTLY as the walk
		// left them. The arm is inside the store rather than in the caller because three
		// callers reach this verb and none of them should have to know which terminal the row
		// is already holding.
		if cs.CompletedAt != nil && cs.FailureReason == FailureReasonUnknown && reason != FailureReasonUnknown {
			if cs.TailFailureDetail == "" {
				cs.TailFailureDetail = detail
			}
			return nil
		}
		stampExit(cs, now)
		if reason != FailureReasonUnknown {
			// WRITE-ONCE, ENFORCED. A row that already carries a failure keeps the FIRST cause:
			// a second, later reason describes what the run did after it had already broken, and
			// overwriting would leave the console explaining the consequence instead of the
			// cause. (The arm above has already taken every row whose recorded terminal was a
			// COMPLETION, so what reaches here is either a fresh row or one that already failed.)
			if cs.FailureReason == FailureReasonUnknown {
				cs.FailureReason = reason
				cs.FailureDetail = detail
			}
			return nil
		}
		switch outcome {
		case ActivityOutcomeCompleted:
			// Reviewed AND merged. Whether that reads as INTEGRATED is the ledger's answer,
			// not a second record written here: an activity is integrated iff every
			// lifecycle phase's gate passed (CoarseBuildStatusFor), which is what turns its
			// node green and unblocks its dependents.
		case ActivityOutcomeSkipped, ActivityOutcomeTakenOver, ActivityOutcomeUnknown:
			// Done, but not reviewed-and-integrated — which the exit stamp above already
			// says, because the gates did not pass. Unknown is unreachable here (the guard
			// above refuses it with no reason) and lands the same way rather than through a
			// default arm that would silently absorb a future member.
		}
		return nil
	}
	return a.store.applyRowMutation(rc.Context, "RecordActivityOutcome", projectID, cred, idempotencyKey, func(p *Project) error {
		// A FAILURE BIRTHS AN UNOPENED ROW (dct Plan 4 Task 3, the fold of the retired
		// RecordActivityFailed). The pump's blocked verdict fails an activity that was never
		// opened and never can be — unclassifiable, or blocked on a dependency that does not
		// resolve, so there is no lifecycle to pin — and the failure must still land as the
		// sticky red node spec §4.3 requires. Only a failure, and only from a writer holding
		// NO row version: a completion, or a claim to hold a version of a row this store does
		// not have, still finds nothing to transition.
		if _, held := p.ActivityExecution[activityID]; !held && reason != FailureReasonUnknown && expectedActivityVersion == NoActivityVersionExpectation {
			var err error
			upsertActivityExecution(p, activityID, func(cs *ActivityExecution) { err = transition(cs) })
			return err
		}
		return withActivityVersion("RecordActivityOutcome", activityID, expectedActivityVersion, transition)(p)
	})
}

// RecordOperatorNote is the fold of the retired note/delivery pair: a note that is
// already addressed to an attempt costs ONE commit, not two. deliveredToAttemptID is
// optional — the ordinary case is a note recorded at a gate for an attempt that does
// not exist yet, which stays pending until the dispatch that carries it.
//
// THAT DISPATCH STAMPS IT BY RE-RECORDING IT (dct Plan 4 Task 3, which deleted the
// retired pair with constructionTransitionAccess). Re-recording a held note with
// identical content and a deliveredToAttemptID stamps it delivered to that attempt at the
// server clock if it was not yet delivered, is a no-op if it was delivered to the same
// attempt (a retried stamp), and is refused as ContractMisuse if it was delivered to
// another — a note is delivered once. A re-record without an attempt never un-delivers.
//
// A REQUEUE NOTE RE-ARMS A TERMINAL ACTIVITY, and it is the ONE note kind that changes the row
// (stage 4b1 task 12; see reopenTerminalRow for the whole rule and why it lives here).
func (a *activityExecutionAccess) RecordOperatorNote(rc fwra.Context, projectID ProjectID, expectedActivityVersion int64, activityID string, note OperatorNoteInput, deliveredToAttemptID string, cred RepoCredential, idempotencyKey fwra.IdempotencyKey) (Version, error) {
	if err := validateOperatorNoteInput(activityID, note); err != nil {
		return 0, err
	}
	now := a.store.now()
	return a.onActivity(rc, "RecordOperatorNote", projectID, expectedActivityVersion, activityID, cred, idempotencyKey, func(cs *ActivityExecution) error {
		for i, n := range cs.OperatorNotes {
			if n.NoteID != note.NoteID {
				continue
			}
			if !sameOperatorNote(n, note) {
				return execMisuse("RecordOperatorNote", fmt.Sprintf(
					"note %q is already recorded on %s with different content; one id names one note", note.NoteID, activityID))
			}
			return stampNoteDelivery(&cs.OperatorNotes[i], activityID, deliveredToAttemptID, now)
		}
		// THE DEDUP COMES FIRST, deliberately: a REPLAY of a requeue must be the same no-op
		// success every other replay is. Re-arming below the dedup would make the second delivery
		// of one note refuse — the row is no longer terminal, because the FIRST delivery cleared
		// it — turning an idempotent verb into one that fails on retry.
		if note.Kind == NoteRequeue {
			if err := reopenTerminalRow(cs, activityID); err != nil {
				return err
			}
		}
		held := OperatorNote{
			NoteID:     note.NoteID,
			Kind:       note.Kind,
			Gate:       note.Gate,
			Text:       note.Text,
			Comments:   slices.Clone(note.Comments),
			RecordedAt: now,
		}
		if deliveredToAttemptID != "" {
			t := now
			held.DeliveredToAttemptID = deliveredToAttemptID
			held.DeliveredAt = &t
		}
		cs.OperatorNotes = append(cs.OperatorNotes, held)
		return nil
	})
}

// stampNoteDelivery is a re-record's delivery half (see RecordOperatorNote): stamp a held
// note delivered to attemptID once, treat the same attempt again as the retry it is, and
// refuse a second, different attempt. An empty attemptID is the plain identical-content
// re-record and changes nothing.
func stampNoteDelivery(n *OperatorNote, activityID, attemptID string, now time.Time) error {
	switch n.DeliveredToAttemptID {
	case attemptID:
		return nil
	case "":
		if attemptID == "" {
			return nil
		}
		t := now
		n.DeliveredToAttemptID, n.DeliveredAt = attemptID, &t
		return nil
	}
	if attemptID == "" {
		return nil
	}
	return execMisuse("RecordOperatorNote", fmt.Sprintf(
		"note %q on %s was already delivered to %s; a note is delivered once", n.NoteID, activityID, n.DeliveredToAttemptID))
}

// reopenTerminalRow re-arms an activity that has EXITED so the pump can select it again. It is
// the whole of the re-open rule, and it rides a REQUEUE note rather than a verb of its own
// (stage 4b1 task 12).
//
// WHY THE ROW NEEDED THIS AT ALL. Terminal was terminal and nothing could undo it: OpenActivity
// refuses an exited row in so many words, the head facts are write-once (a promise that was a
// CONTRACT NOTE until stage 4b3 Task 9 enforced it in RecordActivityOutcome), and the pump's
// eligibility refuses any row a pump has written. So a failed walk, a spent
// variance budget, or an operator's own Skip left an activity NOTHING could ever re-run — the
// operator's only recovery was an amendment to the committed activity list minting a NEW activity
// id, which throws away the ledger that says what already passed.
//
// WHY IT IS A NOTE AND NOT A THIRTEENTH VERB, measured rather than asserted: a thirteenth op on
// this facet puts it past App-C's operation ceiling of 12 and fires DH-CONTRACT-OPCOUNT-MAX,
// which the committed state's own advisory pin asserts ABSENT (designhealth's
// TestGreenFixtureAdvisoriesFire — "the FIRST time the repo has had no Manager contract past
// App-C's ceiling"). `requeue` was already in the OperatorNoteKind vocabulary WITH NO WRITER,
// an operator's re-open is precisely the decision RecordOperatorNote records, and the fold makes
// the audit entry and the re-arm ONE COMMIT — so a crash can no longer leave a re-armed activity
// with nobody's name on it, which two ops could.
//
// WHAT IT CLEARS, AND WHAT IT MUST NOT. Exactly the STICKY HEAD FACTS — StartedAt,
// CompletedAt, FailureReason, FailureDetail and, since stage 4b3, TailFailureDetail.
// Everything below them is the record of work that
// really happened and is KEPT: both append-only ledgers, the lifecycle pin (which OpenActivity
// may re-pin once on the next run, DAG-compatibility-checked and recorded in PinHistory, since
// a re-armed row is no longer live), the classified
// (type, variant), the produced artifacts and the notes. That is what makes the next walk
// re-seed the tasks that PASSED and re-dispatch only what did not, with its per-dispatch counter
// continuing the ledger's own numbering instead of colliding with it.
//
// CLEARING StartedAt IS THE LOAD-BEARING PART, and it looks like the least important: it is what
// PumpWroteRow reads, so a row that keeps it is refused by the pump for ever however clean its
// terminal is. With it clear, the effective phase derives from the attempt ledger alone — the
// LEDGER-PARTIAL case the pump's eligibility already admits — so no selection rule changes, and
// OpenActivity re-stamps it through its ordinary birth path on the next run.
//
// A ROW THAT HAS NOT EXITED IS REFUSED, never quietly accepted: there is nothing to requeue, and
// re-arming a live row would hand a second child the row this one is writing.
func reopenTerminalRow(cs *ActivityExecution, activityID string) error {
	switch phase := CoarsePhaseFor(*cs, nil); phase {
	case ActivityConstructionDone, ActivityConstructionFailed, ActivityConstructionCompletedNotLanded:
		// completedNotLanded JOINS THE TWO TERMINALS, and it is the member the heal exists
		// for: an activity whose merge tail broke has a CompletedAt and no FailureReason, so
		// it has plainly exited and there is nothing live for a requeue to collide with. It
		// is unreachable until Task 9 teaches CoarsePhaseFor to return it; the arm is here
		// because gochecksumtype requires one and because a requeue that refused the one
		// state the operator most needs to clear would be the defect wearing a guard.
		//
		// TailFailureDetail is cleared WITH the other four. It is the third head fact, and
		// its own contract says the requeue note is the only thing that clears it — a
		// re-armed row that kept it would derive a red node over a walk that has restarted.
		cs.StartedAt, cs.CompletedAt = nil, nil
		cs.FailureReason, cs.FailureDetail = FailureReasonUnknown, ""
		cs.TailFailureDetail = ""
		return nil
	case ActivityConstructionNotStarted, ActivityConstructionRunning:
		// A CONFLICT, NOT A CONTRACT MISUSE. The caller's ARGUMENTS are impeccable — the same
		// note against the same activity is legal the moment it exits — so what is wrong is the
		// STATE, and that is the distinction fwra's two kinds carry: ContractMisuse says "this
		// request is malformed, retrying it will never work", Conflict says "not in this state".
		// It matches the facet's own two explicit terminality refusals (OpenActivity on an
		// exited row, DecideReviewRound on a decided round), and the façade maps it to
		// FailedPrecondition for the operator exactly as it already maps those.
		return fwra.New(fwra.Conflict, fmt.Sprintf(
			"projectstate.RecordOperatorNote: activity %s is %v, not finished — a requeue re-arms an activity that already exited, and re-arming a live one would hand a second child the row this one is writing",
			activityID, phase))
	}
	return fwra.New(fwra.Conflict, fmt.Sprintf(
		"projectstate.RecordOperatorNote: activity %s has no coarse phase a requeue can reason about", activityID))
}

// ReadActivityExecution is the NARROW read: one activity's WHOLE execution record —
// the lifecycle pin and the head facts beside the two ledgers, its produced artifacts,
// its operator notes and its per-activity version — without the whole aggregate.
// ReadProject stays for whole-aggregate readers; this exists so a reader that wants one
// activity's history does not have to decode every slot to get it.
//
// It returns the row ENTIRE rather than a two-ledger projection of it (task 3 review).
// A caller reading the ledgers is the same caller that must decide whether the activity
// is still open, which lifecycle its tasks were resolved against, and which version to
// assert on its next write — and a read that hands back the ledgers while withholding the
// facts that make them interpretable is a read that forces a second, wider one.
//
// An activity that was never opened is NotFound, not an empty record that would read as
// "this activity did nothing".
func (a *activityExecutionAccess) ReadActivityExecution(rc fwra.Context, projectID ProjectID, activityID string) (ActivityExecution, error) {
	if activityID == "" {
		return ActivityExecution{}, execMisuse("ReadActivityExecution", "empty activityID")
	}
	cred, err := a.minter.CredentialFor(rc.Context, projectID)
	if err != nil {
		return ActivityExecution{}, err
	}
	p, err := a.store.ReadProject(rc, projectID, cred)
	if err != nil {
		return ActivityExecution{}, err
	}
	cs, ok := p.ActivityExecution[activityID]
	if !ok {
		return ActivityExecution{}, fwra.New(fwra.NotFound, fmt.Sprintf("projectstate.ReadActivityExecution: no activity row for %s", activityID))
	}
	cs.ActivityID = activityID
	return cs, nil
}

// ---- Scenario adapter (deterministic component testing, design §2) ----
//
// The server-side mirror of methodcheck.ScenarioInput over the TYPED Project: it
// projects the committed core use cases (slot 4: one scenario.Diagram per use case
// that carries an activity diagram, plus every actor), the committed System's dynamic
// views (slot 5) and the service-contract operation surface onto the adapter-neutral
// scenario.Input that framework-go/scenario derives from. Node kinds and call modes
// cross as their WIRE names (activityNodeKindNames / callModeNames), exactly what
// methodcheck reads off the on-disk document, so the scenario ids a test plan binds
// (TP-*), the ids the platform's testgen emits against and the ids this server
// renders are ONE canonical set. The adapter lives in this impl file rather than a
// file of its own because the file-layout gate admits no second handwritten file in
// a component package.

// ScenarioInputOf builds the derivation input from p's COMMITTED core use cases
// (slot 4) and COMMITTED System (slot 5): a slot whose Status is not ReviewCommitted
// — drafting, awaiting review, rejected (its model is retained as the redraft
// baseline), withdrawn — contributes nothing, exactly the `Status == committed &&
// model present` gate methodcheck.ScenarioInput applies through slotByKind. The gate
// is what keeps the id set canonical on a design branch: with slot 4 rejected,
// methodcheck's TP-* rules and the platform's testgen derive an empty set, so this
// adapter must too, or the ids a verb binds split from the ids the rules check. A
// project without committed use cases yields an empty input, not an error: there is
// nothing to derive yet, which ForComponent reports as an empty set.
func ScenarioInputOf(p *Project) (scenario.Input, error) {
	return scenarioInputOf(p, false)
}

// scenarioInputOf is ScenarioInputOf with one switch: draftCoreUseCases reads slot 4's model
// whatever its status. The PM's coverage view needs it, because the critique judges a draft that is
// not committed yet; every other reader keeps the committed gate (see ScenarioInputOf).
func scenarioInputOf(p *Project, draftCoreUseCases bool) (scenario.Input, error) {
	in := scenario.Input{Actors: map[string]bool{}, Contracts: map[string]scenario.Contract{}}
	if p == nil {
		return in, errors.New("projectstate.ScenarioInputOf: nil project")
	}
	cu, ok := scenarioCommittedModel[*CoreUseCases](p, KindCoreUseCases)
	if draftCoreUseCases {
		cu, ok = draftCoreUseCasesModel(p)
	}
	if !ok {
		return in, nil
	}
	scenarioAddUseCases(&in, cu)
	if sys, ok := scenarioCommittedModel[*System](p, KindSystem); ok {
		for _, v := range sys.DynamicViews {
			in.Views = append(in.Views, scenarioViewOf(v))
		}
	}
	for key, sc := range p.ServiceContracts {
		in.Contracts[key] = scenarioContractOf(key, sc)
	}
	return in, nil
}

// ComponentScenarios derives the project's canonical scenario set and projects it
// onto component (a serviceContracts key or a slot-5 component id — scenario.Normalize
// folds kebab and camel spellings together): every scenario with at least one
// stimulus into the component, with its stimuli filtered to those. A call into a
// component with several contract facets (projectStateAccess) lands on the facet that
// declares its op (scenario.Contract.FacetOf), so a facet key projects the calls drawn
// to its ops. A Client's projection keeps each actor stimulus's replies (what the actor is
// told, sequencing only); any other component's has them zeroed — the projection
// methodcheck's TP-* rules and testgen make (scenario.ForComponentAs with the contract's
// Client flag), so the set a verb or view shows is the set the gate and the emitter read.
func ComponentScenarios(p *Project, component string) ([]scenario.Scenario, error) {
	if strings.TrimSpace(component) == "" {
		return nil, errors.New("projectstate.ComponentScenarios: component must not be empty")
	}
	in, err := ScenarioInputOf(p)
	if err != nil {
		return nil, err
	}
	all, err := scenario.Derive(in)
	if err != nil {
		return nil, fmt.Errorf("projectstate.ComponentScenarios: %w", err)
	}
	client := false
	for key, ct := range in.Contracts {
		if scenario.Normalize(key) == scenario.Normalize(component) {
			client = ct.Client
		}
	}
	return scenario.ForComponentAs(all, component, client), nil
}

// =====================================================================================
// THE PM COVERAGE VIEW (FPC Task 2.14) — render-on-read, nothing stored.
//
// Every test of a surface is derived from the core use cases' activity diagrams, so the product
// manager's critique has one question the rules cannot answer for it: does each path the customer's
// raw use case promises reach a surface the actor uses, and end in an outcome the actor sees? The
// view lays the derivation's answer out per use case and per path — the door (the Client the actor's
// first stimulus enters through), the replies the actor is told, and the derivation's own defect codes —
// so the PM judges the customer-facing half and the rules keep the structural half.
// =====================================================================================

// CoverageClient is a Client component as the coverage view names its door.
type CoverageClient struct {
	// ID is the component id as the System spells it (the derivation carries it normalized).
	ID string
	// Surface is the Client's stated surface (web, rest, mcpTools, mcpApp), "" when it states none.
	Surface string
}

// CoverageDoor is one path's door as the coverage view states it: a closed sum, so no reader can
// take a door that has not been judged for one that is missing.
//
//sumtype:decl
type CoverageDoor interface {
	isCoverageDoor()
}

// Door is a Client the actor's first stimulus enters through.
type Door struct {
	// Client is the Client component as the System spells its id.
	Client string
	// Surface is that Client's stated surface (web, rest, mcpTools, mcpApp), "" when it states none.
	Surface string
}

// NoDoor is a path none of whose actor-originated stimuli reaches a contracted Client: the finding
// the PM sends back.
type NoDoor struct{}

// DoorPendingArchitecture is a door not yet judged: the artifacts that make a door knowable (the
// System, whose Clients are the doors, and the contracts the stimuli land on) are not recorded, so
// "no door" would be a claim about an architecture that does not exist yet.
type DoorPendingArchitecture struct{}

func (Door) isCoverageDoor()                    {}
func (NoDoor) isCoverageDoor()                  {}
func (DoorPendingArchitecture) isCoverageDoor() {}

// PathCoverage is one derived path of a use case as the PM reads it.
type PathCoverage struct {
	// Scenario is the derived scenario's id (<useCase>-P<n>), the same id every test binds.
	Scenario string
	// Guards are the guards taken on the path, in order, as the diagram spells them.
	Guards []string
	// Door is the way in: the Client the actor's first stimulus enters through, none when no
	// actor-originated stimulus reaches a contracted Client (the SCN-ACTOR-PATH-CLIENT case), or
	// pending while the System is not recorded and the door cannot be judged yet.
	Door CoverageDoor
	// Replies are the path's replies in path order, each "<reply label> → <actor>": the sendSignal's
	// label verbatim and the actor it is addressed to. What the actor is told, never a state.
	Replies []string
	// Problems are the derivation's defect codes (SCN-*) against this path.
	Problems []string
}

// UseCaseCoverage is one use case's paths.
type UseCaseCoverage struct {
	UseCase string
	Paths   []PathCoverage
}

// UseCaseCoverageOf is the coverage of p's core use cases over its COMMITTED System. With
// draftCoreUseCases the core use cases are the slot's model whatever its status — the draft a critique
// is judging — and the System stays the committed one: the architecture a draft is judged against is the
// one that stands.
func UseCaseCoverageOf(p *Project, draftCoreUseCases bool) ([]UseCaseCoverage, error) {
	in, err := scenarioInputOf(p, draftCoreUseCases)
	if err != nil {
		return nil, err
	}
	return UseCaseCoverageFor(in, coverageClientsOf(p), recordedArtifactsOf(p, draftCoreUseCases))
}

// recordedArtifactsOf answers, for p, whether a rule prerequisite is recorded: the same question
// methodcheck.ValidateProject asks before it keeps a rule's findings (RUN-025), over the typed project.
// With draftCoreUseCases the draft the critique is judging counts as the core use cases, as it does for
// the derivation itself. Both switches name every variant of methodcheck's sealed Prerequisite sum
// explicitly (the sum is declared in another module, so the linter cannot enforce it: a new variant
// must be added to both by hand).
func recordedArtifactsOf(p *Project, draftCoreUseCases bool) func(methodcheck.Prerequisite) bool {
	return func(pr methodcheck.Prerequisite) bool {
		if kind, isSlot := prerequisiteSlot(pr); isSlot {
			if kind == KindCoreUseCases && draftCoreUseCases {
				_, drafted := draftCoreUseCasesModel(p)
				return drafted
			}
			slot, ok := slotPtr(p, kind)
			return ok && slot.Status == ReviewCommitted
		}
		switch pr.(type) {
		case methodcheck.RequiresContracts:
			return len(p.ServiceContracts) > 0
		case methodcheck.RequiresContractsSettled:
			return contractsSettled(p)
		case methodcheck.RequiresTestPlan:
			return p.PhaseArtifacts != nil && len(p.PhaseArtifacts.TestPlan) > 0
		case methodcheck.RequiresUIDesign:
			return p.PhaseArtifacts != nil && len(p.PhaseArtifacts.UIDesign) > 0
		case methodcheck.RequiresMission, methodcheck.RequiresGlossary, methodcheck.RequiresScrubbedRequirements,
			methodcheck.RequiresVolatilities, methodcheck.RequiresCoreUseCases, methodcheck.RequiresSystem,
			methodcheck.RequiresOperationalConcepts, methodcheck.RequiresStandardCheck:
			// slot prerequisites, answered above
		}
		return false
	}
}

// contractsSettled answers methodcheck.RequiresContractsSettled over the typed project by decoding it
// into methodcheck's own view, so the window's closing signal is the one definition. A project that
// does not decode is not settled.
func contractsSettled(p *Project) bool {
	raw, err := json.Marshal(p)
	if err != nil {
		return false
	}
	mp, ok, err := methodcheck.DecodeProject(raw)
	if err != nil || !ok {
		return false
	}
	return len(methodcheck.ContractsStillToCome(mp)) == 0
}

// prerequisiteSlot is the artifact slot a prerequisite names, false for a prerequisite that is a
// record of its own (the contracts, a test plan, a UI design).
func prerequisiteSlot(pr methodcheck.Prerequisite) (ArtifactKind, bool) {
	switch pr.(type) {
	case methodcheck.RequiresMission:
		return KindMission, true
	case methodcheck.RequiresGlossary:
		return KindGlossary, true
	case methodcheck.RequiresScrubbedRequirements:
		return KindScrubbedRequirements, true
	case methodcheck.RequiresVolatilities:
		return KindVolatilities, true
	case methodcheck.RequiresCoreUseCases:
		return KindCoreUseCases, true
	case methodcheck.RequiresSystem:
		return KindSystem, true
	case methodcheck.RequiresOperationalConcepts:
		return KindOperationalConcepts, true
	case methodcheck.RequiresStandardCheck:
		return KindStandardCheck, true
	case methodcheck.RequiresContracts, methodcheck.RequiresContractsSettled,
		methodcheck.RequiresTestPlan, methodcheck.RequiresUIDesign:
		// records of their own, or construction progress
	}
	return 0, false
}

// draftCoreUseCasesModel is slot 4's model whatever its status, false when none is drafted.
func draftCoreUseCasesModel(p *Project) (*CoreUseCases, bool) {
	slot, ok := slotPtr(p, KindCoreUseCases)
	if !ok || slot.Model == nil {
		return nil, false
	}
	cu, ok := slot.Model.(*CoreUseCases)
	return cu, ok && cu != nil
}

// coverageClientsOf is the System's Clients by normalized id, with the surface each states.
func coverageClientsOf(p *Project) map[string]CoverageClient {
	out := map[string]CoverageClient{}
	sys, ok := scenarioCommittedModel[*System](p, KindSystem)
	if !ok {
		return out
	}
	for _, c := range sys.Components {
		if c.Kind != CompClient {
			continue
		}
		cc := CoverageClient{ID: c.ID}
		if c.Surface != nil {
			cc.Surface = string(*c.Surface)
		}
		out[scenario.Normalize(c.ID)] = cc
	}
	return out
}

// UseCaseCoverageFor is the derivation's coverage over in, sorted as the derivation is (use case id,
// then scenario id). clients names the doors by normalized component id; a Client the contracts mark but
// the map does not know is named by its normalized id and states no surface.
//
// recorded says which artifacts the project records. A rule's finding is listed only once every
// artifact the rule reads is recorded (methodcheck.RulePrerequisites, RUN-025: the same filter
// ValidateProject applies), and a door is judged only once the artifacts SCN-ACTOR-PATH-CLIENT reads
// are: before that it is DoorPendingArchitecture, never NoDoor.
func UseCaseCoverageFor(in scenario.Input, clients map[string]CoverageClient, recorded func(methodcheck.Prerequisite) bool) ([]UseCaseCoverage, error) {
	report, err := scenario.DeriveReport(in)
	if err != nil {
		return nil, fmt.Errorf("projectstate.UseCaseCoverageFor: %w", err)
	}
	rulePrerequisitesRecorded := func(code string) bool {
		prs, known := methodcheck.RulePrerequisites(methodcheck.RuleID(code))
		if !known {
			// A code methodcheck has no rule for is reported, never silenced (as ValidateProject does).
			return true
		}
		return slices.IndexFunc(prs, func(pr methodcheck.Prerequisite) bool { return !recorded(pr) }) < 0
	}
	doorJudged := rulePrerequisitesRecorded(scenario.ProblemActorPathClient)
	// A stimulus lands on the contract that declares its op, so a Client's FACET (webClientPlan of
	// webClient) is the key a stimulus names; the door is the component the facet belongs to.
	clientKeys := map[string]string{}
	for key, ct := range in.Contracts {
		if !ct.Client {
			continue
		}
		base := scenario.Normalize(key)
		if ct.FacetOf != "" {
			base = scenario.Normalize(ct.FacetOf)
		}
		clientKeys[scenario.Normalize(key)] = base
		clientKeys[base] = base
	}
	diagrams := map[string]scenario.Diagram{}
	for _, d := range in.Diagrams {
		diagrams[d.UseCaseID] = d
	}
	problems := map[string][]string{}
	for _, pr := range report.Problems {
		if rulePrerequisitesRecorded(pr.Code) {
			problems[pr.Scenario] = append(problems[pr.Scenario], pr.Code)
		}
	}
	var out []UseCaseCoverage
	for _, s := range report.Scenarios {
		if len(out) == 0 || out[len(out)-1].UseCase != s.UseCase {
			out = append(out, UseCaseCoverage{UseCase: s.UseCase})
		}
		uc := &out[len(out)-1]
		pc := PathCoverage{
			Scenario: s.ID,
			Guards:   make([]string, 0, len(s.Guards)),
			Replies:  repliesOf(diagrams[s.UseCase], s.Path),
			Problems: append([]string{}, problems[s.ID]...),
		}
		for _, g := range s.Guards {
			pc.Guards = append(pc.Guards, g.Guard)
		}
		pc.Door = DoorPendingArchitecture{}
		if doorJudged {
			pc.Door = coverageDoor(s, clientKeys, clients)
		}
		uc.Paths = append(uc.Paths, pc)
	}
	return out, nil
}

// coverageDoor is the door the path's first actor-originated stimulus enters through: the Client and
// its surface, or NoDoor when no such stimulus reaches a contracted Client.
func coverageDoor(s scenario.Scenario, clientKeys map[string]string, clients map[string]CoverageClient) CoverageDoor {
	for _, st := range s.Stimuli {
		if st.Input.Kind == "call" {
			continue
		}
		base, ok := clientKeys[scenario.Normalize(st.Input.To)]
		if !ok {
			continue
		}
		if c, ok := clients[base]; ok {
			return Door{Client: c.ID, Surface: c.Surface}
		}
		return Door{Client: base}
	}
	return NoDoor{}
}

// repliesOf is the replies along path, in path order, each "<reply label> → <actor>". It reads every
// sendSignal on the path, not only those the derivation attaches to an actor stimulus, so a reply that
// answers no stimulus is still in front of the PM. The label is the diagram's own, verbatim; a reply with
// no linked actor reads as its label alone (UC rules flag the missing addressee).
func repliesOf(d scenario.Diagram, path []string) []string {
	byID := map[string]scenario.Node{}
	for _, n := range d.Nodes {
		byID[n.ID] = n
	}
	out := []string{}
	for _, id := range path {
		n := byID[id]
		if n.Kind != "sendSignal" {
			continue
		}
		if n.LinkedActorID == "" {
			out = append(out, n.Label)
			continue
		}
		out = append(out, n.Label+" → "+n.LinkedActorID)
	}
	return out
}

// doorCell is a door as the table spells it: the Client (and its surface), NONE for a path that reaches no
// Client (that absence is exactly what the PM is there to send back), or the not-yet-judged state a door
// is in while the architecture is not recorded.
func doorCell(d CoverageDoor) string {
	switch d := d.(type) {
	case Door:
		if d.Surface != "" {
			return d.Client + " (" + d.Surface + ")"
		}
		return d.Client
	case NoDoor:
		return "NONE"
	case DoorPendingArchitecture:
		return "not yet judged (architecture pending)"
	}
	return "NONE"
}

// RenderCoverageTable is the coverage as the markdown table the PM reads: one row per path. An empty
// replies cell reads NONE, because that absence is exactly what the PM is there to send back.
func RenderCoverageTable(cov []UseCaseCoverage) string {
	cell := func(items []string, none string) string {
		if len(items) == 0 {
			return none
		}
		esc := make([]string, len(items))
		for i, it := range items {
			esc[i] = strings.ReplaceAll(it, "|", `\|`)
		}
		return strings.Join(esc, "; ")
	}
	var b strings.Builder
	b.WriteString("| Use case | Path | Guards | Door | Replies | Problems |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- |\n")
	for _, uc := range cov {
		for _, p := range uc.Paths {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", uc.UseCase, p.Scenario,
				cell(p.Guards, "—"), doorCell(p.Door), cell(p.Replies, "NONE"), cell(p.Problems, "—"))
		}
	}
	return b.String()
}

// The PM's send-back at the core use cases is a floor under every review preset, and approving over it is
// an override that is on the record with a reason. The record is a blocking system comment on the round
// (the reviewer resolves it, so the override is a deliberate act) and the reason is the approve's own
// feedback notes, which closeGateRound writes as the approve verdict's summary.

// PMCoverageHoldAnchor is where the hold comment is anchored: the draft the PM sent back.
const PMCoverageHoldAnchor = "$.coreUseCases"

// pmCoverageHoldMarker opens the hold comment's text, and with the anchor and the system author is what
// makes it recognisable in a thread.
const pmCoverageHoldMarker = "pmCoverageSendBack: "

// PMCoverageHoldComment is the system comment the PM's send-back lands on the round: a change request, so
// the autogate cannot pass over it and a human approve must resolve it first. detail is the PM's own
// account of what is uncovered.
func PMCoverageHoldComment(detail string) ReviewComment {
	return ReviewComment{
		Anchor:     PMCoverageHoldAnchor,
		AnchorText: "core use cases",
		Text: pmCoverageHoldMarker + "the product manager sent this draft back for coverage, which holds the gate for a human under every review preset. " +
			"Resolve this thread and approve with a reason to override it: " + detail,
		AuthorRole: "system",
		Type:       ReviewCommentTypeChangeRequest,
		Addressee:  ReviewAddresseeArchitect,
	}
}

// PMCoverageHoldIn reports whether the thread carries the PM-coverage hold comment, whatever its status.
func PMCoverageHoldIn(thread []ReviewComment) bool {
	for _, c := range thread {
		if c.AuthorRole == "system" && c.Anchor == PMCoverageHoldAnchor && strings.HasPrefix(c.Text, pmCoverageHoldMarker) {
			return true
		}
	}
	return false
}

// ApproveOverPMCoverageRefusal is the sentence refusing an approve over the PM's send-back that carries no
// reason, "" when the approve may proceed: the thread has no PM-coverage hold, or the notes say why the
// reviewer is overriding it. The open hold itself is refused by the ordinary open-change-request rule.
func ApproveOverPMCoverageRefusal(thread []ReviewComment, notes string) string {
	if !PMCoverageHoldIn(thread) || strings.TrimSpace(notes) != "" {
		return ""
	}
	return "cannot approve over the product manager's coverage send-back without a reason: an approve here is an override, and the override " +
		"is recorded with the reason in the approve's feedback notes"
}

// The acceptance projection of the committed design (FPC plan 4, Amendment C):
// the variants no single client plan covers, which the acceptance test plan binds and the M-ACCEPT
// milestone runs, and the route a failing variant takes back to the work that can fix it.

// AcceptanceContract is the pseudo-contract the acceptance scenarios and their checks are filed
// under: the acceptance plan belongs to no component, so no serviceContracts key names it.
const AcceptanceContract = "acceptance"

// ClientContractKeys is the serviceContracts key of every Client contract, sorted: the cover
// clients scenario.ForAcceptance projects a path through. A facet of a client is a contract of
// its own, as it is for a client plan.
func ClientContractKeys(p *Project) []string {
	var keys []string
	for key, sc := range p.ServiceContracts {
		if strings.EqualFold(sc.Layer, "client") || strings.EqualFold(sc.Interface.Layer, "client") {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// acceptanceDerivation is the derived scenario set and the client keys it is projected over.
func acceptanceDerivation(p *Project) ([]scenario.Scenario, []string, error) {
	if p == nil {
		return nil, nil, errors.New("projectstate.Acceptance: nil project")
	}
	in, err := ScenarioInputOf(p)
	if err != nil {
		return nil, nil, err
	}
	all, err := scenario.Derive(in)
	if err != nil {
		return nil, nil, fmt.Errorf("projectstate.Acceptance: %w", err)
	}
	return all, ClientContractKeys(p), nil
}

// AcceptanceResidual is the acceptance variants no single client projection covers, each with why
// (scenario.AcceptanceResidual over the committed design).
func AcceptanceResidual(p *Project) ([]scenario.Residual, error) {
	all, clients, err := acceptanceDerivation(p)
	if err != nil {
		return nil, err
	}
	return scenario.AcceptanceResidual(all, clients), nil
}

// SystemAcceptanceResidual is the acceptance residual of the committed design projected over the
// committed System's own Client components (sorted ids), independent of which service contracts are
// recorded. No committed System or core use cases yields no residual and a nil error.
func SystemAcceptanceResidual(p *Project) ([]scenario.Residual, error) {
	if p == nil {
		return nil, errors.New("projectstate.SystemAcceptanceResidual: nil project")
	}
	in, err := ScenarioInputOf(p)
	if err != nil {
		return nil, err
	}
	sys, ok := scenarioCommittedModel[*System](p, KindSystem)
	if !ok {
		return nil, nil
	}
	var clients []string
	for _, c := range sys.Components {
		if c.Kind == CompClient {
			clients = append(clients, c.ID)
		}
	}
	sort.Strings(clients)
	// Every System component is a call endpoint, recorded or not: a component without a recorded
	// contract still enters the derivation as one, so a client->manager call is a component call
	// and not an actor stimulus into the manager.
	recorded := map[string]bool{}
	for key, ct := range in.Contracts {
		recorded[scenario.Normalize(key)] = true
		recorded[scenario.Normalize(ct.Component)] = true
		if ct.FacetOf != "" {
			recorded[scenario.Normalize(ct.FacetOf)] = true
		}
	}
	for _, c := range sys.Components {
		if recorded[scenario.Normalize(c.ID)] {
			continue
		}
		in.Contracts[c.ID] = scenario.Contract{Component: c.ID, Client: c.Kind == CompClient}
	}
	all, err := scenario.Derive(in)
	if err != nil {
		return nil, fmt.Errorf("projectstate.SystemAcceptanceResidual: %w", err)
	}
	return scenario.AcceptanceResidual(all, clients), nil
}

// VacuousAcceptancePlanRefusal refuses an acceptance plan that answers no hole while the committed
// design's own residual is non-empty: an empty fill may not pass on an empty form over the recorded
// contracts. It is nil when rec answers at least one hole.
func VacuousAcceptancePlanRefusal(p *Project, rec TestPlanRecord) error {
	if len(rec.Holes) > 0 {
		return nil
	}
	residual, err := SystemAcceptanceResidual(p)
	if err != nil {
		return err
	}
	if len(residual) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var ids []string
	for _, r := range residual {
		if !seen[r.Scenario] {
			seen[r.Scenario] = true
			ids = append(ids, r.Scenario)
		}
	}
	sort.Strings(ids)
	named := ids
	more := ""
	if len(ids) > 10 {
		named = ids[:10]
		more = fmt.Sprintf(" and %d more", len(ids)-10)
	}
	return fmt.Errorf("the acceptance plan answers nothing while the committed design has %d residual acceptance variants no single client plan covers: %s%s; record the client and manager contracts first, then fill the acceptance plan form (getTestPlanForm %s)",
		len(ids), strings.Join(named, ", "), more, AcceptanceContract)
}

// AcceptanceScenarios is the residual variants themselves, sorted by variant id: what the
// acceptance plan binds. A variant covered by one client projection is not among them.
func AcceptanceScenarios(p *Project) ([]scenario.Scenario, error) {
	all, clients, err := acceptanceDerivation(p)
	if err != nil {
		return nil, err
	}
	residual := scenario.AcceptanceResidual(all, clients)
	var out []scenario.Scenario
	for _, v := range scenario.ForAcceptance(all, clients) {
		if scenario.IsResidual(residual, v.ID) {
			out = append(out, v)
		}
	}
	return out, nil
}

// AcceptanceRouteInfo is where a failing acceptance variant is routed.
type AcceptanceRouteInfo struct {
	Scenario string
	// Components is every component a call of the path's dynamic-view steps names as an endpoint,
	// in path order, each once: the components the failure may be in.
	Components []string
	// ClientActivity is the committed activity that builds the client the variant's first actor
	// stimulus enters through ("" when no activity builds it): the one to re-open.
	ClientActivity string
}

// AcceptanceRoute names the components on the path of one acceptance variant and the client
// activity to re-open. The variant must be a residual one: a covered variant is its client plan's.
func AcceptanceRoute(p *Project, variant string) (AcceptanceRouteInfo, error) {
	scenarios, err := AcceptanceScenarios(p)
	if err != nil {
		return AcceptanceRouteInfo{}, err
	}
	i := slices.IndexFunc(scenarios, func(s scenario.Scenario) bool { return s.ID == variant })
	if i < 0 {
		return AcceptanceRouteInfo{}, fmt.Errorf("projectstate.AcceptanceRoute: %q is not a residual acceptance variant of this project", variant)
	}
	v := scenarios[i]
	return AcceptanceRouteInfo{Scenario: variant, Components: pathComponents(p, v), ClientActivity: clientActivityOf(p, v)}, nil
}

// AcceptanceRouteLine is one failing variant's line of the acceptance gate's hold comment: the
// components on its path and the route back to the work that can fix it. The route is the reopen the
// Manager already has (OverrideActivity, retry: a new attempt on the activity's integration task from
// a fresh branch off main); nothing reopens automatically, the gate is a human's. A variant whose
// client no activity builds says so.
func AcceptanceRouteLine(r AcceptanceRouteInfo) string {
	line := r.Scenario + ": components on path: " + strings.Join(r.Components, ", ") + " — route: "
	if r.ClientActivity == "" {
		client := r.Scenario[strings.LastIndex(r.Scenario, "@")+1:]
		return line + "no client activity derives for " + client
	}
	return line + "OverrideActivity(" + r.ClientActivity + ", retry): a new attempt on its integration task from a fresh branch off main"
}

// pathComponents is the components the variant's use case's view names across the steps attached to
// the variant's path nodes. A call endpoint is a component when the System has one by that id. Every
// client a node's calls enter through is on the path, the variant's cover client or not: a variant is
// residual because an outcome one actor has is shown on a client another did not call through, so a
// failure of it is in a client the stimulus did not enter by (earmark E21).
func pathComponents(p *Project, v scenario.Scenario) []string {
	sys, ok := scenarioCommittedModel[*System](p, KindSystem)
	if !ok {
		return nil
	}
	isComponent := map[string]bool{}
	for _, c := range sys.Components {
		isComponent[c.ID] = true
	}
	var out []string
	add := func(id string) {
		if isComponent[id] && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	for _, dv := range sys.DynamicViews {
		if dv.UseCaseID != v.UseCase {
			continue
		}
		for _, node := range v.Path {
			for _, st := range dv.Steps {
				if st.ActivityNodeID != node {
					continue
				}
				for _, c := range st.Calls {
					add(c.From)
					add(c.To)
				}
			}
		}
	}
	return out
}

// clientActivityOf is the committed activity whose component the variant's first stimulus enters.
func clientActivityOf(p *Project, v scenario.Scenario) string {
	if len(v.Stimuli) == 0 {
		return ""
	}
	list, ok := scenarioCommittedModel[*ActivityList](p, KindActivityList)
	if !ok {
		return ""
	}
	to := v.Stimuli[0].Input.To
	for _, it := range list.Activities {
		if it.ComponentID != "" && scenario.Normalize(it.ComponentID) == to {
			return it.Name
		}
	}
	return ""
}

// scenarioCommittedModel returns the slot's model as M only when the slot is
// ReviewCommitted and holds a non-nil model of that type — the server-side spelling
// of methodcheck's Slot.committed() (status == committed && len(model) > 0), via the
// same slotPtr + Status == ReviewCommitted guard the rest of this file applies.
func scenarioCommittedModel[M interface {
	ArtifactModel
	comparable
}](p *Project, kind ArtifactKind) (M, bool) {
	var zero M
	slot, ok := slotPtr(p, kind)
	if !ok || slot.Status != ReviewCommitted || slot.Model == nil {
		return zero, false
	}
	m, ok := slot.Model.(M)
	if !ok || m == zero {
		return zero, false
	}
	return m, true
}

// scenarioAddUseCases records every use case's actors and one Diagram per use case
// that carries an activity diagram, sorted by use-case id.
func scenarioAddUseCases(in *scenario.Input, cu *CoreUseCases) {
	for _, d := range cu.Decisions {
		uc := d.UseCase
		for _, a := range uc.Actors {
			in.Actors[a.ID] = true
		}
		if uc.Activity == nil {
			continue
		}
		in.Diagrams = append(in.Diagrams, scenarioDiagramOf(uc))
	}
	sort.SliceStable(in.Diagrams, func(i, j int) bool { return in.Diagrams[i].UseCaseID < in.Diagrams[j].UseCaseID })
}

// scenarioDiagramOf hands a use case's activity diagram through with its node kinds
// as wire names; the typed model's nil pointers for absent nullable fields become
// the "" the derivation reads as absent.
func scenarioDiagramOf(uc UseCase) scenario.Diagram {
	d := scenario.Diagram{UseCaseID: uc.ID, Title: uc.Name}
	for _, n := range uc.Activity.Nodes {
		d.Nodes = append(d.Nodes, scenario.Node{
			ID: n.ID, Kind: activityNodeKindNames[n.Kind], Label: n.Label, RoleName: n.RoleName,
			LinkedActorID: derefString(n.LinkedActorID), DecidedBy: derefString(n.DecidedBy),
		})
	}
	for _, e := range uc.Activity.Edges {
		d.Edges = append(d.Edges, scenario.Edge{From: e.From, To: e.To, Guard: e.Guard})
	}
	return d
}

// scenarioViewOf projects one dynamic view step by step, keeping call order.
func scenarioViewOf(v DynamicView) scenario.View {
	view := scenario.View{UseCaseID: v.UseCaseID}
	for _, st := range v.Steps {
		s := scenario.Step{NodeID: st.ActivityNodeID}
		for _, c := range st.Calls {
			s.Calls = append(s.Calls, scenario.Call{From: c.From, To: c.To, Mode: callModeNames[c.Mode], Label: c.Label, Alt: derefString(c.Alt)})
		}
		view.Steps = append(view.Steps, s)
	}
	return view
}

// scenarioContractOf keeps a contract's operation surface (op names + param names)
// under its serviceContracts key, which is what the derivation resolves call labels
// against. A contract whose `component` names a different component is a facet of it
// (FacetOf) — methodcheck's contractOf, spelled over the server's types.
func scenarioContractOf(key string, sc ServiceContract) scenario.Contract {
	ct := scenario.Contract{Component: key, Interface: sc.Interface.Name, Client: strings.EqualFold(sc.Layer, "client") || strings.EqualFold(sc.Interface.Layer, "client")}
	if sc.Component != "" && scenario.Normalize(sc.Component) != scenario.Normalize(key) {
		ct.FacetOf = sc.Component
	}
	for _, op := range sc.Interface.Operations {
		o := scenario.Op{Name: op.Name}
		for _, prm := range op.Params {
			o.Params = append(o.Params, prm.Name)
		}
		ct.Ops = append(ct.Ops, o)
	}
	return ct
}

// derefString is "" for a nil pointer, the pointee otherwise.
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// =====================================================================================
// RULE ATTRIBUTION — which artifact slot owns fixing a methodcheck rule's findings.
// =====================================================================================
//
// Moved here from cmd/aiarch-state-mcp/staleness.go (agent task spec, Task B2) so the
// slot-scoped severity policy and the task spec's rule checks read ONE registry: the
// draft/critique rule check of a slot's task (TaskSpecFor) runs exactly the families
// this table attributes to that slot.

// RuleAttribution classifies where a methodcheck rule's findings are FIXED.
type RuleAttribution int

const (
	// AttribNone — structural / whole-document / unknown rule id. NEVER downgraded:
	// a rule this table does not know is treated at full severity by construction.
	AttribNone RuleAttribution = iota
	// AttribSlot — the finding is owned by one Phase-1/2 artifact slot (the kind
	// returned alongside): only that slot's own amendment can fix it.
	AttribSlot
	// AttribTesting — the finding is owned by .testingState (the STP-* System-Test-Plan
	// family), written by Phase-3 construction jobs, never by a design-slot session. For
	// any design ambient slot it is therefore always an OTHER-slot finding.
	AttribTesting
	// AttribActivityExecution — the finding is owned by .activityExecution (the REC-*
	// activity-record family, activityrecords.go): the ledger the delivery Manager and
	// the construction venue write, never a design-slot session. For any design ambient
	// slot it is therefore always an OTHER-owner finding.
	AttribActivityExecution
	// AttribContract — the finding is owned by a component's detailed design (a
	// serviceContracts entry), which no design-slot session writes. Only AttributeOwned
	// answers it: the contract is the typed owner's, and a rule id alone cannot name it.
	AttribContract
)

// ruleExactAttributions is consulted BEFORE the prefix table, by exact id. The test-plan
// families (framework-go/testplan) break the prefix table's assumption that families are
// disjoint dash-terminated prefixes: OBS and OBS-E, PRE and PRE-E, RUNAS and RUNAS-E, DISC and
// DISC-E share their stems. The plan families (∀) are the testing state's; the design twins (∃)
// are their typed owner's slot, which an id alone cannot name, so they attribute to nothing here
// (full severity) and AttributeOwned resolves them from the finding's owner.
var ruleExactAttributions = map[string]struct {
	kind  ArtifactKind
	class RuleAttribution
}{
	string(testplan.OBS):    {0, AttribTesting},
	string(testplan.PRE):    {0, AttribTesting},
	string(testplan.RUNAS):  {0, AttribTesting},
	string(testplan.DISC):   {0, AttribTesting},
	string(testplan.VALUE):  {0, AttribTesting},
	string(testplan.STALE):  {0, AttribTesting},
	string(testplan.OBSE):   {0, AttribNone},
	string(testplan.PREE):   {0, AttribNone},
	string(testplan.RUNASE): {0, AttribNone},
	string(testplan.DISCE):  {0, AttribNone},
}

// ruleSlotAttributionPrefixes is the FALLBACK attribution, consulted only for a rule id
// methodcheck does not know (its prerequisite registry has no entry) or whose latest
// prerequisite is not a design slot. The families it still serves are the ones the app
// and the live design-health tier emit themselves: DH-, PA-, REC-, STP-, GEN-, ... For
// every id methodcheck knows, AttributeRule derives the owner from the rule's
// prerequisites instead (see ruleOwnerFromPrerequisites): a prefix cannot say which slot's
// amendment can first fix a rule, because rules named for one slot's subject (UC-*) are
// emitted by the whole-architecture validator and only become judgeable once the System is
// recorded. Prefixes are disjoint (each ends in a dash; SYSTEM-/USECASE- cannot collide
// with SYS-/UC- because the dash position differs). Rule families with no entry (ALIGN-*,
// CODE-/MODEL-EDGE — the code-walk rules ValidateProjectJSON never emits) fall through to
// AttribNone and keep full severity.
var ruleSlotAttributionPrefixes = []struct {
	prefix string
	kind   ArtifactKind
	class  RuleAttribution
}{
	{"GLOSS-", KindGlossary, AttribSlot},
	{"SR-", KindScrubbedRequirements, AttribSlot},
	{"VOL-", KindVolatilities, AttribSlot},
	{"CUC-", KindCoreUseCases, AttribSlot},
	{"UC-", KindCoreUseCases, AttribSlot},
	{"USECASE-", KindSystem, AttribSlot},
	{"SYSTEM-", KindSystem, AttribSlot},
	{"SYS-", KindSystem, AttribSlot},
	{"DV-", KindSystem, AttribSlot},
	{"CC-", KindSystem, AttribSlot},
	{"ARCH-", KindSystem, AttribSlot},
	{"APPC-", KindSystem, AttribSlot},
	{"OPC-", KindOperationalConcepts, AttribSlot},
	{"DEP-", KindOperationalConcepts, AttribSlot},
	{"STD-", KindStandardCheck, AttribSlot},
	{"STP-", 0, AttribTesting},
	// App-side activity-record rules (cmd/aiarch-state-mcp activityrecords.go): the
	// activity execution ledger against the checkout and the recorded runs.
	// Construction-owned, like STP-*.
	{"REC-", 0, AttribActivityExecution},
	// App-side cross-artifact rules (cmd/aiarch-state-mcp crossartifact.go). Attribution
	// follows the subject slot exactly like DEP-*: the PA-RATECARD-* consistency is fixed
	// by a PlanningAssumptions amendment. The ACT-* System×ActivityList join rules this
	// entry used to sit beside are retired 2026-08-09 (coverage moved from validation
	// to derivation).
	{"PA-", KindPlanningAssumptions, AttribSlot},
	// Live design-health tier (internal/engine/designhealth). The DH-* rules are the
	// mechanical systemDesign directives + joins; their subject is the architecture,
	// so a DH-* Error is fixed by a systemDesign amendment. Attributing the whole
	// family to the System slot keeps a DH-* Error from deadlocking a session amending
	// a different slot (the same posture as the DV-*/USECASE-* System-attributed rules
	// that also read sibling slots). This one prefix is ALSO how the
	// Volatilities↔System (slot3↔slot5) join rules — DH-VOL-ENCAP-MISSING, DH-VOL-TRACE,
	// and DH-COMP-VOL-DANGLING (the component-side typed encapsulatesVolatilities
	// dangling-reference direction of the same join) — avoid the amendment deadlock: a
	// Volatilities amendment that renames/removes a volatility sees them downgrade as
	// other-slot findings, while the System amendment that CAN fix the typed lists
	// keeps them at full severity. Finer sub-attribution (DH-OBJ-* →
	// businessAlignment) is a later refinement; System is the dominant owner and the
	// authoring-gate slot these run under.
	{"DH-", KindSystem, AttribSlot},
	// Generator-capability rules (GEN-SURFACE-SUPPORTED): the subject is the System's Clients, so
	// a System amendment is the one that fixes them.
	{"GEN-", KindSystem, AttribSlot},
}

// prerequisiteRecordingOrder is the order the Method records the artifacts a methodcheck
// rule can name as a prerequisite (methodcheck.PrerequisiteName spelling). A rule becomes
// judgeable when the LAST of its prerequisites is recorded, so that artifact's slot owns it.
var prerequisiteRecordingOrder = []string{
	"mission", "glossary", "scrubbedRequirements", "volatilities", "coreUseCases", "system",
	"operationalConcepts", "standardCheck", "serviceContracts",
	"phaseArtifacts.testPlan", "phaseArtifacts.uiDesign",
}

// ruleOwnerFromPrerequisites derives the owning design slot of a methodcheck rule from its
// declared prerequisites: the latest one in recording order, mapped to the ArtifactKind
// with that wire name. ok is false when methodcheck does not know the id, it declares no
// prerequisite, or the latest is a non-slot record (contracts, test plan, UI design) — the
// caller then falls back to the prefix table.
func ruleOwnerFromPrerequisites(ruleID string) (ArtifactKind, bool) {
	prs, known := methodcheck.RulePrerequisites(methodcheck.RuleID(ruleID))
	if !known || len(prs) == 0 {
		return 0, false
	}
	latest, latestRank := "", -1
	for _, pr := range prs {
		name := methodcheck.PrerequisiteName(pr)
		rank := slices.Index(prerequisiteRecordingOrder, name)
		if rank > latestRank {
			latest, latestRank = name, rank
		}
	}
	if latestRank < 0 {
		return 0, false
	}
	kind, isKind := ArtifactKindFromWireName(latest)
	if !isKind || kind < KindMission || kind > KindStandardCheck {
		return 0, false
	}
	return kind, true
}

// AttributeRule resolves a rule id to its owning slot (AttribSlot + kind), the testing
// state (AttribTesting), the activity ledger (AttribActivityExecution), or no
// attribution (AttribNone — full severity always). A rule methodcheck knows is owned by the
// slot that records its LATEST prerequisite; the prefix table answers for the rest. The test-plan
// families are answered first, by exact id (ruleExactAttributions).
func AttributeRule(ruleID string) (ArtifactKind, RuleAttribution) {
	if e, ok := ruleExactAttributions[ruleID]; ok {
		return e.kind, e.class
	}
	if kind, ok := ruleOwnerFromPrerequisites(ruleID); ok {
		return kind, AttribSlot
	}
	for _, e := range ruleSlotAttributionPrefixes {
		if strings.HasPrefix(ruleID, e.prefix) {
			return e.kind, e.class
		}
	}
	return 0, AttribNone
}

// AttributeOwned is AttributeRule for a caller holding a typed finding (validate.Run's Plan): the
// owner names the slot, which a design twin's id cannot. The architecture's finding is the System's
// slot, the use cases' the core use cases' slot, a detailed design's the contract it names
// (AttribContract), the plan's the testing state, and a platform gap is no artifact's (AttribNone,
// full severity). ruleID is kept for symmetry with AttributeRule and for an owner that is unknown.
func AttributeOwned(ruleID string, o testplan.Owner) (ArtifactKind, RuleAttribution) {
	switch o.(type) {
	case testplan.Architecture:
		return KindSystem, AttribSlot
	case testplan.UseCases:
		return KindCoreUseCases, AttribSlot
	case testplan.DetailedDesign:
		return 0, AttribContract
	case testplan.ThisPlan:
		return 0, AttribTesting
	case testplan.Platform:
		return 0, AttribNone
	}
	return AttributeRule(ruleID)
}

// RulePrefixesFor is the sorted set of rule-id prefixes AttributeRule attributes to the
// slot kind: the rule families a slot's own amendment owns. Empty for a slot no family
// is attributed to (mission: ALIGN-* is unattributed). The exact-id test-plan families are not
// prefixes and attribute to no slot by id, so they never appear here.
func RulePrefixesFor(kind ArtifactKind) []string {
	var out []string
	for _, e := range ruleSlotAttributionPrefixes {
		if e.class == AttribSlot && e.kind == kind {
			out = append(out, e.prefix)
		}
	}
	slices.Sort(out)
	return out
}

// =====================================================================================
// AI-AGENT PRICING — the Claude API price list and the per-class default rate spec.
// =====================================================================================
//
// Moved here from the delivery Manager (agent task spec, Task B2) so the SDP's per-class
// build-cost rates and the task spec's per-task cost estimate price tokens the same way.
//
//	rate($/day) = MegatokensInPerDay × price_in + MegatokensOutPerDay × price_out
//
// The class→model default is the charter's model: line (methodassets.ModelForAgent), the
// same alias the jobs pass to --model. Pure + deterministic (no clock, no RNG, no I/O) so
// the SDP assembly stays replay-safe.

// modelPrice is the Claude API price for one model, in USD MINOR UNITS (cents) per
// megatoken (MTok). Source: Anthropic price list (F11b) — fable $10/$50, opus $5/$25,
// sonnet $3/$15, haiku $1/$5 per MTok in/out.
type modelPrice struct {
	inCentsPerMTok  float64
	outCentsPerMTok float64
}

// apiPricing is the per-model Claude API price list, keyed by model family alias.
var apiPricing = map[string]modelPrice{
	"fable":  {inCentsPerMTok: 1000, outCentsPerMTok: 5000}, // $10 in / $50 out
	"opus":   {inCentsPerMTok: 500, outCentsPerMTok: 2500},  // $5 in / $25 out
	"sonnet": {inCentsPerMTok: 300, outCentsPerMTok: 1500},  // $3 in / $15 out
	"haiku":  {inCentsPerMTok: 100, outCentsPerMTok: 500},   // $1 in / $5 out
}

// priceFamily normalizes a model id to its apiPricing family key. The rate card's
// modelId may be authored as a FULL API id ("claude-opus-4-8", "claude-haiku-4-5-20251001")
// while apiPricing is keyed by short family names — the exact-key lookup silently
// priced EVERY full id as sonnet (found live on gtdapp 2026-07-11: the opus architect
// class costed at sonnet rates). Substring match on the lowercased id; unknown ids
// keep the documented sonnet fallback via priceOf.
func priceFamily(modelID string) string {
	id := strings.ToLower(modelID)
	for _, fam := range [...]string{"fable", "opus", "sonnet", "haiku"} {
		if strings.Contains(id, fam) {
			return fam
		}
	}
	return id
}

// priceOf is the model's price, sonnet's for an unknown model id (never panics).
func priceOf(modelID string) modelPrice {
	if price, ok := apiPricing[priceFamily(modelID)]; ok {
		return price
	}
	return apiPricing["sonnet"]
}

// Default token throughput per agent-day (F11a). Kept uniform across classes so the cost
// SPREAD between classes comes purely from the model tier. Tunable per-class via
// PlanningAssumptions.RateCard.
const (
	defaultMTokInPerDay  = 2.0 // ~2M input tokens / agent-day (context + tool results)
	defaultMTokOutPerDay = 0.5 // ~0.5M output tokens / agent-day (generated code + notes)
)

// defaultModelForClass returns the model a class's charter declares, defaulting an
// UNKNOWN class (one no charter backs, e.g. a stale "architect" fixture) to sonnet so
// rate derivation never fails a valid option.
func defaultModelForClass(class string) string {
	if m, ok := methodassets.ModelForAgent(class); ok && m != "" {
		return m
	}
	return "sonnet"
}

// DefaultRateSpec returns the default AI rate spec for a worker class: uniform
// throughput on the model the class's charter declares.
func DefaultRateSpec(class string) WorkerRateSpec {
	return WorkerRateSpec{
		ModelID:             defaultModelForClass(class),
		MegatokensInPerDay:  defaultMTokInPerDay,
		MegatokensOutPerDay: defaultMTokOutPerDay,
	}
}

// RateForSpec turns a rate spec into a USD/day Money via the Claude API price list. An
// unknown model id falls back to sonnet pricing (never panics). Deterministic integer
// truncation (no rounding-mode ambiguity) matches the estimationEngine's cost math.
func RateForSpec(spec WorkerRateSpec) Money {
	price := priceOf(spec.ModelID)
	cents := spec.MegatokensInPerDay*price.inCentsPerMTok + spec.MegatokensOutPerDay*price.outCentsPerMTok
	return Money{MinorUnits: int64(cents), Currency: "USD"}
}

// ContractKeyOf is the .serviceContracts key of the committed System's component
// componentID — ContractKeyFor of it — and false when the System is not committed, does
// not name the component, or names a Resource (which has no contract). The stored key is
// read and held to the derivation: an in-memory System whose stored key disagrees (one
// the codec would refuse) resolves to no key rather than to either spelling.
func ContractKeyOf(p *Project, componentID string) (string, bool) {
	sys, ok := scenarioCommittedModel[*System](p, KindSystem)
	if !ok {
		return "", false
	}
	for i := range sys.Components {
		c := sys.Components[i]
		if c.ID != componentID {
			continue
		}
		key, keyed := ContractKeyFor(c)
		if !keyed || c.ContractKey == nil || *c.ContractKey != key {
			return "", false
		}
		return key, true
	}
	return "", false
}

// =====================================================================================
// AGENT TASK SPEC — the deterministic per-task spec (spec 2026-10-11 §4).
// =====================================================================================
//
// The review Engine (internal/engine/review, DeriveTaskSpec) is the ONE resolver of what an agent
// task is configured to do: who runs it, on which model at what estimated cost, with which prompt
// and tools, which files it may change (edit scope) and which typed checks decide it (FPC ruling
// 5). This file keeps the half only the project state knows: TaskFactsFor (the activity's
// classification, the model and estimate from the rate card and effort, the slot rule
// attribution), the check kinds and timeouts, the schema version and the gate-side glob
// matchers the edit-scope gate holds a spec to.

// The kinds of typed check.
const (
	CheckKindRule     = "rule"     // methodcheck rule families over the project state
	CheckKindCommand  = "command"  // a shell command run in the checkout
	CheckKindSmoke    = "smoke"    // the composed app boots through its run contract and answers /readyz, the SPA and /mcp
	CheckKindScenario = "scenario" // one generated scenario test
	// CheckKindAdmission is Tier 2 admission: the project document builds through the whole
	// generator chain (scaffold, every generator, go build, go vet) over a scratch module. The
	// venue runs it at the tasks whose merge COMMITS an artifact; no record verb does.
	CheckKindAdmission = "admission"
)

// Model sources: where a task's model came from.
const (
	modelSourceProjectOverride = "projectOverride" // PlanningAssumptions.RateCard[class].ModelID
	modelSourceCharter         = "charter"         // the charter's model: line
)

// anyPath is the edit-scope glob that admits every repo path: the explicit scope of a
// task whose edit set cannot be derived.
const anyPath = "**"

// The allowances the null-subject run's budget is made of, in seconds (the review Engine derives
// each check's timeout from the same four).
const (
	// DiscriminateRunTimeoutSec is the allowance of one scenario-host run of a WEB scenario inside
	// testgen's -discriminate (`go tool webscenarios`, one process per run: the real subject once
	// per scenario, then once per stimulus operation with that operation nulled). A run boots its
	// substrate (about 5 s on a developer machine); the allowance is three times that, for a
	// slower runner. A Go scenario's runs are not separate processes: they are subtests of one
	// `go test` per package and phase (DiscriminatePackageSec, DiscriminateInProcessRunSec).
	DiscriminateRunTimeoutSec = 15

	// DiscriminateInProcessRunSec is the allowance of one Go scenario run as a subtest of its
	// package's generated TestDiscriminate: the scenario's own work, about 5 s on a developer
	// machine, with the package build and the substrate boot paid once per process.
	DiscriminateInProcessRunSec = 5

	// DiscriminatePackageSec is the allowance of one Go package's `go test` processes in the
	// null-subject run (the baselines, then the nulled runs): the package build-and-link and
	// the scenario host's boot, twice, and the retry of a host that did not come up.
	DiscriminatePackageSec = 30

	// DevstackBootSec is the allowance of one boot of the composed app through its run contract,
	// on top of a run's own: every client scenario of the null-subject run launches the app (a
	// devstack per `go test`, or per web scenario through the scenario host), which provisions
	// Postgres and Temporal, builds the server and the SPA, and waits for /readyz.
	DevstackBootSec = 120
)

// TaskSpecSchemaVersion is the generation of the task spec's shape and of the review Engine's
// derivation rules (and of TaskFactsFor's). Bump it with any change that makes a spec resolved by an older
// aiarch-state-mcp differ from the server's — a field, a scope or check rule, the hash
// encoding — so a stale state tool is named as stale, not reported as "task spec
// drifted" (R56). The method-assets half of StateToolVersion covers the prompts,
// charters and lifecycles.
const TaskSpecSchemaVersion = 10

// StateToolVersion is the generation of the task-spec code a binary carries: the
// method-assets module version it was built with (from its own build info; a workspace
// build reports "(devel)") and TaskSpecSchemaVersion. The server and the aiarch-state-mcp
// binary it runs must agree on it, or they resolve different specs (R56):
// `aiarch-state-mcp version` prints it, and the local rail compares it with its own
// before gating.
func StateToolVersion() string {
	ver := "unknown"
	mod := reflect.TypeFor[methodassets.MethodSpec]().PkgPath()
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path != mod {
				continue
			}
			ver = d.Version
			if d.Replace != nil {
				ver = d.Replace.Version
			}
			if ver == "" {
				ver = "(devel)"
			}
		}
	}
	return fmt.Sprintf("method-assets %s; spec-schema %d", ver, TaskSpecSchemaVersion)
}

// TaskFacts is what the project state knows about one lifecycle task that the review Engine
// (which derives the task spec, FPC ruling 5) cannot read from the design: the activity's
// classification (the lifecycle it walks), the model it runs on and its cost estimate (the rate
// card and the activity's effort days), and the rule families attributed to the slot a design
// task writes. The review Engine may not import this package, so the facts cross as this plain
// record and the caller hands them over beside the project document.
type TaskFacts struct {
	Activity     string
	Task         string
	ComponentID  string
	LifecycleKey string
	// Surface is the committed activity item's stated surface; "" for none.
	Surface   Surface
	Model     SpecModelFacts
	SlotRules SlotRuleFacts
}

// SpecModelFacts is the model a task runs on and what it is estimated to cost; all zero for a
// task that runs no agent.
type SpecModelFacts struct {
	ID, Source          string
	TokensIn, TokensOut int64
	USD                 float64
}

// SlotRuleFacts is the artifact slot a design task writes (its wire name) and the rule-id
// prefixes attributed to it; both empty when the task writes no attributed slot.
type SlotRuleFacts struct {
	Slot     string
	Prefixes []string
}

// TaskFactsFor resolves the facts of one lifecycle task of one committed activity (or of one
// of the three reserved design-prefix activities, which resolve before any plan is committed).
// An activity that is not in the committed list, that matches no classification rule, whose
// lifecycle the method assets do not carry, or a task the lifecycle does not name, is an error.
func TaskFactsFor(p *Project, activityID, taskID string) (TaskFacts, error) {
	if p == nil {
		return TaskFacts{}, errors.New("projectstate.TaskFactsFor: nil project")
	}
	item, ok := committedActivityItemOf(p, activityID)
	if !ok {
		item, ok = designPrefixItem(activityID)
	}
	if !ok {
		return TaskFacts{}, fmt.Errorf("projectstate.TaskFactsFor: no activity %q in the committed activity list", activityID)
	}
	row := p.ActivityExecution[activityID]
	row.ActivityID = activityID
	typ, variant, _, classified := ResolveConstructionRow(row, item)
	if !classified {
		return TaskFacts{}, fmt.Errorf("projectstate.TaskFactsFor: activity %q (workerClass %q, coding=%v) matches no activity-classification rule", activityID, item.WorkerClass, item.Coding)
	}
	key := LifecycleKeyFor(typ, variant)
	lc, ok := methodassets.LifecycleFor(key)
	if !ok {
		return TaskFacts{}, fmt.Errorf("projectstate.TaskFactsFor: the method assets carry no lifecycle %q", key)
	}
	ms, err := methodassets.MethodSpecFor(key, taskID, commandArgs(lc, taskID, item.ComponentID, activityID))
	if err != nil {
		return TaskFacts{}, fmt.Errorf("projectstate.TaskFactsFor: %w", err)
	}
	facts := TaskFacts{
		Activity: activityID, Task: taskID, ComponentID: item.ComponentID, LifecycleKey: key, Surface: item.Surface,
		Model: specModel(p, ms, lc, item),
	}
	if ms.ArtifactKind != "" {
		if kind, ok := ArtifactKindFromWireName(strings.ToLower(ms.ArtifactKind[:1]) + ms.ArtifactKind[1:]); ok {
			facts.SlotRules = SlotRuleFacts{Slot: kind.WireName(), Prefixes: RulePrefixesFor(kind)}
		}
	}
	return facts, nil
}

// ActivityLifecycle is the lifecycle an activity of the committed list walks.
func ActivityLifecycle(p *Project, activityID string) (methodassets.Lifecycle, error) {
	item, ok := committedActivityItemOf(p, activityID)
	if !ok {
		return methodassets.Lifecycle{}, fmt.Errorf("no activity %q in the committed activity list", activityID)
	}
	row := p.ActivityExecution[activityID]
	row.ActivityID = activityID
	typ, variant, _, classified := ResolveConstructionRow(row, item)
	if !classified {
		return methodassets.Lifecycle{}, fmt.Errorf("activity %q matches no activity-classification rule", activityID)
	}
	lc, ok := methodassets.LifecycleFor(LifecycleKeyFor(typ, variant))
	if !ok {
		return methodassets.Lifecycle{}, fmt.Errorf("the method assets carry no lifecycle for activity %q", activityID)
	}
	return lc, nil
}

// generatedFilesGlobSuffix turns "<dir>" into the one non-trivial glob the grammar admits
// besides "<dir>/**": "<dir>/**/*.gen.*", every path under dir whose file name carries a
// ".gen." infix (testgen's purely generated outputs, never its once-seeded hooks files).
const generatedFilesGlobSuffix = "/**/*.gen.*"

// ValidEditScopeGlob reports whether g is in the edit-scope glob grammar, the one the
// edit-scope gate matches: exactly "**" (every path), "<dir>/**" (every path under a
// literal dir), "<dir>/**/*.gen.*" (every generated file under a literal dir), or a
// literal repo-relative path. No other wildcard is admitted, so the gate never has to
// guess what a glob means.
func ValidEditScopeGlob(g string) bool {
	if g == anyPath {
		return true
	}
	lit, ok := strings.CutSuffix(g, "/**")
	if !ok {
		lit, _ = strings.CutSuffix(g, generatedFilesGlobSuffix)
	}
	return lit != "" && !strings.ContainsAny(lit, "*?[\\") && !strings.HasPrefix(lit, "/") &&
		!strings.HasSuffix(lit, "/") && !slices.Contains(strings.Split(lit, "/"), "..")
}

// IsTestCodePath reports whether p is test code no task's edit scope ever admits (FPC GC-1:
// an agent writes no test code, so it cannot write a file that runs inside the built app).
// That is every Playwright file the runner executes under uitests/ (everything under generated/,
// any *.spec.ts, any hooks.ts; the project's manifests stay wiring), the Go scenario tests testgen generates from the reviewed plan (*_scenarios.gen_test.go,
// null.gen_test.go), and the once-seeded hooks files the old binding model had agents fill
// (*_hooks_test.go). The job generates AND commits the generated ones before the agent runs, so
// they are never in an agent's per-attempt diff; gen-tests-check holds them current, and the
// activity-level net diff against main admits the ones testgen writes, whatever the task and
// without byte equality, while the activity runs an integration task (admitActivityGeneratedTests);
// an integration task's own per-attempt diff admits them only byte-equal to regeneration
// (admitRegeneratedTests). An agent writes no test code, so excluding them from every scope costs
// it nothing.
// The grammar has no exclusion syntax; this is the one built-in exclusion, applied by
// EditScopeGlobMatch to every glob, "**" included.
func IsTestCodePath(p string) bool {
	base := path.Base(p)
	if strings.HasPrefix(p, "uitests/") || strings.Contains(p, "/uitests/") {
		// The Playwright project's own manifests (package.json, tsconfig, lockfile) are wiring,
		// not tests; everything the runner executes is.
		rest := p[strings.Index(p, "uitests/")+len("uitests/"):]
		return strings.HasPrefix(rest, "generated/") || strings.HasSuffix(base, ".spec.ts") || base == "hooks.ts"
	}
	return base == "null.gen_test.go" || strings.HasSuffix(base, "_scenarios.gen_test.go") || strings.HasSuffix(base, "_hooks_test.go")
}

// EditScopeGlobMatch reports whether the repo-relative path p matches the edit-scope glob
// g: "**" is every path, "<dir>/**" every path under dir (a path boundary), "<dir>/**/*.gen.*"
// every generated file under dir, a literal path only itself. A glob outside the grammar
// matches nothing. The ONE matcher, for the gate and the tests alike.
func EditScopeGlobMatch(g, p string) bool {
	if !ValidEditScopeGlob(g) || IsTestCodePath(p) {
		return false
	}
	if g == anyPath {
		return true
	}
	if dir, ok := strings.CutSuffix(g, "/**"); ok {
		return strings.HasPrefix(p, dir+"/")
	}
	if dir, ok := strings.CutSuffix(g, generatedFilesGlobSuffix); ok {
		base := path.Base(p)
		return strings.HasPrefix(p, dir+"/") && (strings.Contains(base, ".gen.") || strings.HasSuffix(base, ".gen_test.go"))
	}
	return p == g
}

// committedActivityItemOf is the committed activity list's item named activityID.
func committedActivityItemOf(p *Project, activityID string) (ActivityItem, bool) {
	list, ok := scenarioCommittedModel[*ActivityList](p, KindActivityList)
	if !ok {
		return ActivityItem{}, false
	}
	for _, it := range list.Activities {
		if it.Name == activityID {
			return it, true
		}
	}
	return ActivityItem{}, false
}

// designPrefixItem synthesizes the activity item of one of the three reserved
// design-prefix activities (designActivityTypes) for a project whose committed activity
// list does not hold it — a fresh project, whose requirements, architecture and project
// design run before any plan is committed (ruling R33). The item is the plan's fixed
// prefix as DerivePlan emits it (noncoding, owned by the system architect) WITHOUT its
// effort: no plan has estimated it, so the spec's estimate is zero, which reads as
// unestimated rather than a guess. Every other id is not a design-prefix activity.
func designPrefixItem(activityID string) (ActivityItem, bool) {
	if _, ok := designActivityType(activityID); !ok {
		return ActivityItem{}, false
	}
	return ActivityItem{Name: activityID, WorkerClass: designPrefixWorkerClass, Coding: false}, true
}

// designPrefixWorkerClass owns the design prefix (estimation's designPrefixActivities).
const designPrefixWorkerClass = "system-architect"

// isDesignMode reports whether a manifest mode is a design-slot job mode.
func isDesignMode(mode string) bool {
	return mode == "draft" || mode == "critique" || mode == "answer"
}

// commandArgs is the task command's $ARGUMENTS, exactly as the jobs pass them: design
// commands take none, construction-style commands take <component_id> <activity_id>, and a
// command of an activity that builds no component (the acceptance test plan) takes <activity_id>.
func commandArgs(lc methodassets.Lifecycle, taskID, componentID, activityID string) []string {
	for _, t := range lc.Tasks {
		if t.ID != taskID || t.Command == "" {
			continue
		}
		if m, ok := methodassets.ManifestFor(t.Command); ok && isDesignMode(m.Mode) {
			return nil
		}
		if componentID == "" {
			return []string{activityID}
		}
		return []string{componentID, activityID}
	}
	return nil
}

// specModel resolves the task's model (the project's rate-card override for its class,
// else the charter's) and its cost estimate. A task with no command runs no agent and
// has no model.
func specModel(p *Project, ms methodassets.MethodSpec, lc methodassets.Lifecycle, item ActivityItem) SpecModelFacts {
	if ms.Command == "" || ms.Kind == methodassets.LifecycleTaskJob {
		// A review a human decides, and a venue job whose command is only a routing slug, run no agent.
		return SpecModelFacts{}
	}
	pa, paOK := scenarioCommittedModel[*PlanningAssumptions](p, KindPlanningAssumptions)
	out := SpecModelFacts{ID: ms.Model, Source: modelSourceCharter}
	rate := DefaultRateSpec(ms.WorkerClass)
	if paOK {
		if card, ok := pa.RateCard[ms.WorkerClass]; ok {
			rate = card
			if card.ModelID != "" {
				out.ID, out.Source = card.ModelID, modelSourceProjectOverride
			}
		}
	}
	rate.ModelID = out.ID
	out.TokensIn, out.TokensOut, out.USD = taskEstimate(item.EffortDays, taskShare(lc, ms.Phase), rate)
	return out
}

// taskShare is the task's share of its activity's effort: its phase's weight split evenly
// over the phase's agent-run tasks (every task with a command — dispatches and agentic
// critiques alike), so the commanded tasks' estimates sum to the activity's cost. Zero
// when the phase has no weight or no commanded task.
func taskShare(lc methodassets.Lifecycle, phase string) float64 {
	weight := 0
	for _, ph := range lc.Phases {
		if ph.ID == phase {
			weight = ph.Weight
		}
	}
	commanded := 0
	for _, t := range lc.Tasks {
		if t.Phase == phase && t.Command != "" {
			commanded++
		}
	}
	if weight <= 0 || commanded == 0 {
		return 0
	}
	return float64(weight) / 100 / float64(commanded)
}

// taskEstimate prices days×share agent-days at the rate's throughput. Any missing input
// (no effort, no share, no model) is a zero estimate, not a guess.
func taskEstimate(days, share float64, rate WorkerRateSpec) (tokensIn, tokensOut int64, usd float64) {
	if days <= 0 || share <= 0 || rate.ModelID == "" {
		return 0, 0, 0
	}
	in := int64(days * share * rate.MegatokensInPerDay * 1e6)
	out := int64(days * share * rate.MegatokensOutPerDay * 1e6)
	price := priceOf(rate.ModelID)
	cents := float64(in)/1e6*price.inCentsPerMTok + float64(out)/1e6*price.outCentsPerMTok
	return in, out, math.Round(cents) / 100
}

// contractLayer is a contract's Method layer, from either place a contract states it.
func contractLayer(p *Project, contract string) string {
	sc := p.ServiceContracts[contract]
	if sc.Layer != "" {
		return sc.Layer
	}
	return sc.Interface.Layer
}

// lookupSystemComponent finds a component of the committed System by id.
func lookupSystemComponent(p *Project, id string) *Component {
	sys, ok := scenarioCommittedModel[*System](p, KindSystem)
	if !ok {
		sys, ok = p.SystemDesign.Model.(*System)
		if !ok || sys == nil {
			return nil
		}
	}
	for i := range sys.Components {
		if sys.Components[i].ID == id {
			return &sys.Components[i]
		}
	}
	return nil
}

// WebScenariosArgv is the command that runs a browser surface's generated Playwright project under
// the scenario host (`go tool webscenarios`), from the module directory: -C is the repo-root
// `uitests` project as that directory reaches it ("uitests" for a module at the repo root,
// "../uitests" for one nested below it), -config the contract's generated config, and the rest the
// Playwright selection (-project surface, or -grep <scenario>).
func WebScenariosArgv(moduleDir, contract string, selection ...string) []string {
	ui, err := filepath.Rel(moduleDir, "uitests")
	if err != nil {
		ui = "uitests"
	}
	argv := []string{"go", "tool", "webscenarios", "-C", filepath.ToSlash(ui), "-config", "generated/" + contract + "/playwright.config.gen.ts"}
	return append(argv, selection...)
}

// IsClientComponent reports whether a component of the committed System is a Client.
func IsClientComponent(p *Project, componentID string) bool {
	c := lookupSystemComponent(p, componentID)
	return c != nil && c.Kind == CompClient
}

// uiDialectDefs is the web dialect every browser operation speaks (the-method-testing §1), the one
// $defs document every browser contract carries and projectStateAccess's own $defs repeat:
// sum-typed UIAction and UIObservable ({"kind","model"} envelopes over a design element target),
// and a UIObservation of at least one observable. The kinds are the platform's one list,
// methodcheck.UIActionKinds / UIObservableKinds, which testgen exports as the kinds it emits;
// TestBrowserContractDialect holds this document to them, and TestDialectDefsAreProjectStateAccessDefs
// holds projectStateAccess's copy to it. A contract carrying another kind is refused at record time
// (methodcheck's TP rules hold every binding to the same dialect).
//
//go:embed uidialect.defs.json
var uiDialectDefs []byte

// RecordBrowserContract writes a browser surface's contract from the design, in the same
// mutation that records its UI design and again on every re-record. Beyond the operation names
// the contract holds nothing an author adds, so nobody authors it and methodcheck CONTRACT-CLIENT-OPS
// holds it to these names. A family already holding exactly them is left alone, so hand-split
// facets stay.
func RecordBrowserContract(p *Project, componentID string) error {
	c := lookupSystemComponent(p, componentID)
	if c == nil || !isBrowserSurface(c) {
		return fmt.Errorf("recording a UI design: %q is not a browser surface (web or mcpApp) of the committed System", componentID)
	}
	key, _ := ContractKeyFor(*c)
	ops, err := browserOps(p, c.ID)
	if err != nil {
		return fmt.Errorf("recording the UI design of %q: %w", componentID, err)
	}
	if len(ops) == 0 {
		return fmt.Errorf("recording the UI design of %q: no use case's dynamic view has an actor call it, so it has no operations; that is a design defect, not something to record around", componentID)
	}
	have, err := familyOps(p, c.ID)
	if err != nil {
		return err
	}
	want := slices.Sorted(slices.Values(ops))
	in, err := ScenarioInputOf(p)
	if err != nil {
		return err
	}
	readOnly := browserReadOnly(p, in, c)
	if slices.Equal(have, want) {
		refreshBrowserFlags(p, key, readOnly)
		return nil
	}
	sc, err := browserContract(key, c.Name, ops, readOnly)
	if err != nil {
		return fmt.Errorf("recording the UI design of %q: %w", componentID, err)
	}
	maps.DeleteFunc(p.ServiceContracts, func(name string, other ServiceContract) bool { return other.Component == key && name != key })
	if p.ServiceContracts == nil {
		p.ServiceContracts = map[string]ServiceContract{}
	}
	p.ServiceContracts[key] = sc
	return nil
}

// browserOps derives a surface's operations from the labels of the actor calls into it.
func browserOps(p *Project, componentID string) ([]string, error) {
	in, err := ScenarioInputOf(p)
	if err != nil {
		return nil, err
	}
	var labels []string
	for _, v := range in.Views {
		for _, st := range v.Steps {
			for _, call := range st.Calls {
				if call.To == componentID && in.Actors[call.From] {
					labels = append(labels, call.Label)
				}
			}
		}
	}
	return scenario.ClientOps(labels)
}

// familyOps is the sorted operations of the contracts a call into a component resolves against.
func familyOps(p *Project, componentID string) ([]string, error) {
	in, err := ScenarioInputOf(p)
	if err != nil {
		return nil, err
	}
	ops, _ := scenario.FamilyOps(in, componentID)
	return ops, nil
}

// browserContract builds the derived contract: no goPackage, so testgen routes it to Playwright,
// each operation in the web dialect with its spelling kept literal.
func browserContract(key, name string, ops []string, readOnly map[string]bool) (ServiceContract, error) {
	type param struct {
		Name   string         `json:"name"`
		Schema map[string]any `json:"schema"`
	}
	type operation struct {
		Name   string         `json:"name"`
		Params []param        `json:"params"`
		Result map[string]any `json:"result"`
		Error  bool           `json:"error"`
		// ReadOnly is derived from the Manager ops the surface fans into (browserReadOnly), never authored.
		ReadOnly bool `json:"readOnly,omitempty"`
	}
	operations := make([]operation, 0, len(ops))
	for _, op := range ops {
		operations = append(operations, operation{
			Name:     op,
			Params:   []param{{Name: "action", Schema: map[string]any{"$ref": "#/$defs/UIAction"}}},
			Result:   map[string]any{"$ref": "#/$defs/UIObservation"},
			ReadOnly: readOnly[op],
		})
	}
	raw, err := json.Marshal(map[string]any{
		"component": key,
		"layer":     "Client",
		"title":     key + " contract",
		"$defs":     json.RawMessage(uiDialectDefs),
		"interface": map[string]any{"name": name, "layer": "client", "operations": operations},
	})
	if err != nil {
		return ServiceContract{}, err
	}
	var sc ServiceContract
	if err := json.Unmarshal(raw, &sc); err != nil {
		return ServiceContract{}, fmt.Errorf("the derived contract does not fit its schema: %w", err)
	}
	return sc, nil
}

// TemporalClientDep is the Temporal control-plane client every Manager's constructor takes first:
// durable execution is mandatory for every Manager (platform-runtime-doctrine), and the
// composition root threads the dialed client to this dep.
var TemporalClientDep = ContractDep{Name: "client", GoType: "client.Client", GoImport: "go.temporal.io/sdk/client"}

// ManagerDepsFromSystem is the ONE derivation of a Manager's constructor deps from the design: the
// Temporal client, then one component dep per Engine, ResourceAccess or Utility the System draws
// an edge to from the Manager, in relationship order, without duplicates, each named and keyed by
// the target's contract key. A Resource is reached through its ResourceAccess and a peer Manager
// through the bus, so neither is a dep; an edge's mode does not matter. A target whose recorded
// contract has no Go package, or that the System marks buildStatus external and that has no
// contract at all, is external and built nowhere, so it is no constructor param. A
// target with no recorded contract yet is refused, naming it and its activity: the network orders
// a Manager's dependency activities before it. The deps are the design's, as the layer is: nobody
// authors them.
func ManagerDepsFromSystem(p Project, componentID string) ([]ContractDep, error) {
	sys, ok := p.SystemDesign.Model.(*System)
	if !ok || sys == nil {
		return nil, fmt.Errorf("the project has no System model, so the Manager %q has no deps to derive", componentID)
	}
	byID := make(map[string]Component, len(sys.Components))
	for _, c := range sys.Components {
		byID[c.ID] = c
	}
	if c, ok := byID[componentID]; !ok || c.Kind != CompManager {
		return nil, fmt.Errorf("the System names no Manager %q, so it has no deps to derive", componentID)
	}
	deps := []ContractDep{TemporalClientDep}
	seen := map[string]bool{}
	for _, r := range sys.Relationships {
		target, ok := byID[r.To]
		if r.From != componentID || !ok || seen[r.To] || !managerDepKind(target.Kind) {
			continue
		}
		seen[r.To] = true
		key, _ := ContractKeyFor(target)
		sc, recorded := p.ServiceContracts[key]
		if uncontractedExternal(target, recorded) {
			// Supplied outside the project and never contracted (the ambient Manager -> logging
			// edge): nothing builds it here, so its contract is no constructor param.
			continue
		}
		if !recorded {
			return nil, fmt.Errorf("the Manager %q depends on %s %q, which has no recorded contract (%s); its constructor takes that contract's interface, so record %q's contract first",
				componentID, target.Kind, target.ID, componentActivityPhrase(p, target.ID), key)
		}
		if sc.GoPackage == "" {
			continue
		}
		deps = append(deps, ContractDep{Name: key, Component: key})
	}
	return deps, nil
}

// uncontractedExternal is whether target is marked buildStatus external and has no recorded contract.
func uncontractedExternal(target Component, recorded bool) bool {
	return !recorded && target.BuildStatus != nil && *target.BuildStatus == "external"
}

// managerDepKind is whether a Manager's edge to a component of kind k is a constructor dep.
func managerDepKind(k ComponentKind) bool {
	return k == CompEngine || k == CompResourceAccess || k == CompUtility
}

// componentActivityPhrase names the planned activity that builds a component, for a refusal.
func componentActivityPhrase(p Project, componentID string) string {
	if list, ok := p.ActivityList.Model.(*ActivityList); ok && list != nil {
		for _, a := range list.Activities {
			if a.ComponentID == componentID {
				return "it is built by activity " + a.Name
			}
		}
	}
	return "no planned activity builds it"
}

// RecordMachineClientContracts writes every built machine client's contract from the design and the
// Manager contracts recorded so far, in the mutation that records a Manager's. Nobody authors one: its
// operations are the Manager operations the views reach through that client, spelled as its generated
// routes or tools, over the Manager's own params, results and types. One Manager's goes under the
// client's contract key and each further one under a facet of it, because a package serves one
// surface. A derived contract is rewritten every time, so a Manager re-recorded with new params or
// types carries them to its clients. A hand-written family already holding exactly those names is
// left alone.
func RecordMachineClientContracts(p *Project) error {
	sys, ok := p.SystemDesign.Model.(*System)
	if !ok || sys == nil {
		return nil
	}
	in, err := ScenarioInputOf(p)
	if err != nil {
		return err
	}
	for i := range sys.Components {
		c := &sys.Components[i]
		if c.Kind != CompClient || c.Surface == nil || !isMachineSurface(*c.Surface) {
			continue
		}
		if err := recordMachineClient(p, in, c); err != nil {
			return fmt.Errorf("deriving the contract of machine client %q: %w", c.ID, err)
		}
	}
	return nil
}

func recordMachineClient(p *Project, in scenario.Input, c *Component) error {
	reached := machineClientReach(p, in, c)
	if len(reached) == 0 {
		return nil
	}
	key, _ := ContractKeyFor(*c)
	var want []string
	for _, ops := range reached {
		for _, op := range ops {
			want = append(want, op.Name())
		}
	}
	slices.Sort(want)
	if have, _ := scenario.FamilyOps(in, c.ID); slices.Equal(have, want) && !machineFamilyDerived(p, key) {
		return nil
	}
	maps.DeleteFunc(p.ServiceContracts, func(name string, other ServiceContract) bool { return other.Component == key && name != key })
	filing := machineClientFiling(p, key, reached)
	for _, filed := range slices.Sorted(maps.Keys(filing)) {
		manager := filing[filed]
		sc, err := machineClientContract(p, c, key, manager, reached[manager])
		if err != nil {
			return err
		}
		p.ServiceContracts[filed] = sc
	}
	return nil
}

// machineClientReach is what the views reach through the machine client c, by Manager contract key
// (scenario.ManagerOpsThrough). A Client may call a Utility (a pub/sub subscription, say); that is no
// Manager operation to expose, so it is no part of the derived contract.
func machineClientReach(p *Project, in scenario.Input, c *Component) map[string][]scenario.ManagerOp {
	reached := scenario.ManagerOpsThrough(in, c.ID)
	maps.DeleteFunc(reached, func(contract string, _ []scenario.ManagerOp) bool {
		return strings.EqualFold(contractLayer(p, contract), "utility")
	})
	return reached
}

// machineClientFiling is where the derivation files a machine client's view of each Manager it reaches,
// filed key → the Manager's contract key: the first Manager (by key) under the client's own key, each
// other under the key suffixed with the Manager's interface name less "Manager".
func machineClientFiling(p *Project, key string, reached map[string][]scenario.ManagerOp) map[string]string {
	out := map[string]string{}
	for n, manager := range slices.Sorted(maps.Keys(reached)) {
		filed := key
		if n > 0 {
			filed = key + strings.TrimSuffix(p.ServiceContracts[manager].Interface.Name, "Manager")
		}
		out[filed] = manager
	}
	return out
}

// MachineClientMirrors is, for every contract a machine client files (RecordMachineClientContracts),
// the Manager contract it mirrors. A machine client's contract is derived, never designed: no activity
// drafts it and no review judges it, so a finding its detailed design owns is the mirrored Manager's
// design to cure (MirroredOwner). Empty when the project has no System or its views do not load.
func MachineClientMirrors(p *Project) map[string]string {
	out := map[string]string{}
	sys, ok := p.SystemDesign.Model.(*System)
	if !ok || sys == nil {
		return out
	}
	in, err := ScenarioInputOf(p)
	if err != nil {
		return out
	}
	for i := range sys.Components {
		c := &sys.Components[i]
		if c.Kind != CompClient || c.Surface == nil || !isMachineSurface(*c.Surface) {
			continue
		}
		key, _ := ContractKeyFor(*c)
		maps.Copy(out, machineClientFiling(p, key, machineClientReach(p, in, c)))
	}
	return out
}

// MirroredOwner is o with a machine client's detailed design replaced by the design of the Manager its
// contract mirrors (MachineClientMirrors): the platform owns a finding at DetailedDesign{<Manager>}
// when it redirected every remedy to the fronted Manager, and splits it into the Client's and the
// Manager's otherwise; both halves are the Manager's design to cure, so both route there. Any other
// owner is o.
func MirroredOwner(mirrors map[string]string, o testplan.Owner) testplan.Owner {
	if d, ok := o.(testplan.DetailedDesign); ok {
		if manager, mirrored := mirrors[d.Component]; mirrored {
			return testplan.DetailedDesign{Component: manager}
		}
	}
	return o
}

// derivedContractMark is in the title of every contract derived from a Manager's.
const derivedContractMark = " contract, derived from "

// machineFamilyDerived reports whether a client's contract family is one this derivation wrote.
func machineFamilyDerived(p *Project, key string) bool {
	return strings.Contains(p.ServiceContracts[key].Title, derivedContractMark)
}

// clientSurfaceKind parses a Client's stated surface; false for a component that is not a Client
// or states none.
func clientSurfaceKind(c *Component) (projectmodel.SurfaceKind, bool) {
	if c == nil || c.Kind != CompClient || c.Surface == nil {
		return nil, false
	}
	kind, err := projectmodel.ParseSurface(string(*c.Surface))
	if err != nil {
		return nil, false
	}
	return kind, true
}

// isBrowserSurface reports a Client whose surface is hand-built UI: web or mcpApp.
func isBrowserSurface(c *Component) bool {
	kind, ok := clientSurfaceKind(c)
	if !ok {
		return false
	}
	switch kind.(type) {
	case projectmodel.WebSurface, projectmodel.MCPAppSurface:
		return true
	case projectmodel.RESTSurface, projectmodel.MCPToolsSurface:
		return false
	}
	return false
}

// isMachineSurface reports a surface that is a generated machine client: rest or mcpTools.
func isMachineSurface(s Surface) bool {
	kind, err := projectmodel.ParseSurface(string(s))
	if err != nil {
		return false
	}
	switch kind.(type) {
	case projectmodel.RESTSurface, projectmodel.MCPToolsSurface:
		return true
	case projectmodel.WebSurface, projectmodel.MCPAppSurface:
		return false
	}
	return false
}

// mcpOutputSchema is what an MCP tool returns for a Manager's result: its structured output.
func mcpOutputSchema(result json.RawMessage) json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"result":` + string(result) + `},"required":["result"],"additionalProperties":false}`)
}

// machineClientContract is the client's view of one Manager's contract, kept to the reached ops and
// the types they use, filed where its generated code lands.
func machineClientContract(p *Project, c *Component, key, manager string, ops []scenario.ManagerOp) (ServiceContract, error) {
	kind, ok := clientSurfaceKind(c)
	if !ok {
		return ServiceContract{}, fmt.Errorf("%q states no surface", c.ID)
	}
	source := p.ServiceContracts[manager]
	if !strings.EqualFold(contractLayer(p, manager), "manager") {
		return ServiceContract{}, fmt.Errorf("it calls %q, which is not a Manager", manager)
	}
	raw, err := json.Marshal(source)
	if err != nil {
		return ServiceContract{}, err
	}
	names := make([]string, 0, len(ops))
	for _, op := range ops {
		names = append(names, op.Op)
	}
	exposed, err := clientgen.ExposedContract(raw, names)
	if err != nil {
		return ServiceContract{}, err
	}
	var sc ServiceContract
	if err := json.Unmarshal(exposed, &sc); err != nil {
		return ServiceContract{}, err
	}
	for i := range sc.Interface.Operations {
		op := &sc.Interface.Operations[i]
		op.Name = scenario.ClientOpName(source.Interface.Name, op.Name)
		if _, mcp := kind.(projectmodel.MCPToolsSurface); mcp && len(op.Result) > 0 {
			op.Result = mcpOutputSchema(op.Result)
		}
	}
	leaf := path.Base(source.GoPackage)
	switch kind.(type) {
	case projectmodel.MCPToolsSurface:
		sc.GoPackage = path.Join(clientgen.ClientPackage(c.Name), leaf)
	case projectmodel.RESTSurface:
		sc.GoPackage = path.Join("internal/client/web", leaf)
	case projectmodel.WebSurface, projectmodel.MCPAppSurface:
		return ServiceContract{}, fmt.Errorf("%q has surface %s, which is hand-built UI with a browser contract, not a generated machine client", c.ID, kind.Surface())
	}
	sc.Component, sc.Layer, sc.Title = key, "Client", key+derivedContractMark+manager
	sc.Interface.Name, sc.Interface.Layer = c.Name+strings.TrimSuffix(source.Interface.Name, "Manager"), "client"
	sc.Deps, sc.Infra = nil, nil
	// A Client declares no error model of its own: the Manager's travels with the Manager's
	// contract, and its $def is no part of the exposed operations' schemas.
	sc.ErrorModel, sc.ErrorKinds = nil, nil
	return sc, nil
}

// ---- binding model v2 (FPC plan 2) ----

// BrowserDialectDefs is the $defs document every browser contract carries, as raw JSON.
func BrowserDialectDefs() json.RawMessage { return json.RawMessage(uiDialectDefs) }

// readVerbs are the Method operation-name prefixes that mark a side-effect-free read in any layer
// (Describe returns a description of something, a schedule's say, and changes nothing).
var readVerbs = []string{"Get", "Read", "List", "Query", "Observe", "Retrieve", "Fetch", "Describe"}

// layerReadVerbs are the prefixes that mark a read in ONE layer only: a ResourceAccess recalls, a
// Utility's subscription only listens and publishes nothing, a Manager's Open shows a list or a
// view of it. The same prefix elsewhere is not a read (a ResourceAccess's OpenActivity and
// OpenBranch write), so none of these is a verb for every layer.
var layerReadVerbs = map[string][]string{
	"resourceaccess": {"Recall"},
	"utility":        {"Subscribe"},
	"manager":        {"Open"},
	// A surface's Open shows a list or a view of it: what an acceptance probe reads to see what the
	// member's browser shows (FPC plan 4).
	"client": {"Open"},
}

// OperationReadOnly classifies a contract operation by its name and layer: every Engine operation
// (Engines are pure computation), and any other operation whose name begins with a read verb. It is
// the classifier of the leaves (Engine, ResourceAccess, Utility operations) and of the internal tool
// catalog's readOnlyHint. It is NOT how a Manager's or a surface's operation is classified: those
// are read-only only by their designed call chain (ManagerOpsReadOnly, browserReadOnly), never by
// their name.
func OperationReadOnly(layer, operation string) bool {
	if strings.EqualFold(layer, "engine") {
		return true
	}
	verbs := append(slices.Clone(readVerbs), layerReadVerbs[strings.ToLower(layer)]...)
	return slices.ContainsFunc(verbs, func(v string) bool { return strings.HasPrefix(operation, v) })
}

// ApplyRuleWaivers downgrades to Warning every Error finding of a rule that a waiver names, for as
// long as the waiver holds: today is on or before its expires day (YYYY-MM-DD). A waiver with no
// readable expiry holds for nothing, so a typo fails closed. The downgraded message says why.
//
// typed is, by position, the testplan finding each finding was rendered from (nil, or short, for a
// methodcheck finding). A finding the platform owns (testplan.Platform: a generator or harness gap)
// is never waived: a waiver is the project's exception to its own design, and no exception of the
// project's cures the platform's gap.
func ApplyRuleWaivers(waivers []RuleWaiver, today time.Time, findings []methodcheck.Finding, typed []*testplan.Finding) []methodcheck.Finding {
	if len(waivers) == 0 {
		return findings
	}
	day := today.UTC().Format("2006-01-02")
	held := map[string]RuleWaiver{}
	for _, w := range waivers {
		if _, err := time.Parse("2006-01-02", w.Expires); err == nil && day <= w.Expires {
			held[w.Rule] = w
		}
	}
	out := make([]methodcheck.Finding, len(findings))
	for i, f := range findings {
		out[i] = f
		if w, ok := held[string(f.RuleID)]; ok && f.Severity == methodcheck.SeverityError && !platformOwned(typed, i) {
			out[i].Severity = methodcheck.SeverityWarning
			out[i].Message += " [downgraded to warning: waived until " + w.Expires + ": " + w.Reason + "]"
		}
	}
	return out
}

// platformOwned reports whether the finding at position i was rendered from one the platform owns.
func platformOwned(typed []*testplan.Finding, i int) bool {
	if i >= len(typed) || typed[i] == nil {
		return false
	}
	_, ok := typed[i].Owner().(testplan.Platform)
	return ok
}

// decodeStrictJSON decodes raw into v refusing any field v does not declare and any trailing data.
// A custom UnmarshalJSON is not covered by the outer decoder's DisallowUnknownFields, so each one
// here restates it.
func decodeStrictJSON(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("unexpected data after the value")
	}
	return nil
}

// decodeSum strictly decodes a {"kind","model"} envelope into the variant factory(kind) names; an
// unknown kind, an absent model, or a field the variant does not declare is an error.
func decodeSum[T any](raw []byte, what string, factory func(string) (T, bool)) (T, error) {
	var zero T
	var env struct {
		Kind  string          `json:"kind"`
		Model json.RawMessage `json:"model"`
	}
	if err := decodeStrictJSON(raw, &env); err != nil {
		return zero, fmt.Errorf("%s: expected a {\"kind\",\"model\"} envelope: %w", what, err)
	}
	v, ok := factory(env.Kind)
	if !ok {
		return zero, fmt.Errorf("%s: unknown kind %q", what, env.Kind)
	}
	if len(env.Model) == 0 {
		return zero, fmt.Errorf("%s %q: no model", what, env.Kind)
	}
	if err := decodeStrictJSON(env.Model, v); err != nil {
		return zero, fmt.Errorf("%s %q: %w", what, env.Kind, err)
	}
	return v, nil
}

// ---- the test plan record (SPEC §5.9) ----
//
// A TestPlanRecord is the engineer's fill of a contract's plan form, and the acceptance plan is one too.
// Its one strict codec is framework-go's (testplan.DecodePlan: an unknown field at any level, an unknown
// fill kind or a missing required field is refused), so a record is first held to it and only then
// read into these generated types, envelope by envelope. A record this RA reads is therefore exactly one
// the generators read, and one the platform refuses never enters the aggregate.

// UnmarshalJSON decodes a plan record, refused unless testplan.DecodePlan admits it.
func (r *TestPlanRecord) UnmarshalJSON(raw []byte) error {
	if _, err := testplan.DecodePlan(raw); err != nil {
		return err
	}
	var aux struct {
		Contract   string                     `json:"contract"`
		FormDigest string                     `json:"formDigest"`
		Principals map[string]Principal       `json:"principals"`
		Subjects   map[string]ExtraSubject    `json:"subjects"`
		Holes      map[string]json.RawMessage `json:"holes"`
		AuthoredAt *time.Time                 `json:"authoredAt"`
	}
	if err := decodeStrictJSON(raw, &aux); err != nil {
		return fmt.Errorf("test plan: %w", err)
	}
	holes, err := decodeFillMap(aux.Holes, "hole")
	if err != nil {
		return fmt.Errorf("test plan: %w", err)
	}
	*r = TestPlanRecord{Contract: aux.Contract, FormDigest: aux.FormDigest, Principals: aux.Principals,
		Subjects: aux.Subjects, Holes: holes, AuthoredAt: aux.AuthoredAt}
	return nil
}

// MarshalJSON writes a plan record with every fill as its {"kind","model"} envelope; the maps the
// schema requires are written even when empty.
func (r TestPlanRecord) MarshalJSON() ([]byte, error) {
	holes, err := marshalFillMap(r.Holes)
	if err != nil {
		return nil, fmt.Errorf("test plan %s: %w", r.Contract, err)
	}
	principals, subjects := r.Principals, r.Subjects
	if principals == nil {
		principals = map[string]Principal{}
	}
	if subjects == nil {
		subjects = map[string]ExtraSubject{}
	}
	return json.Marshal(struct {
		Contract   string                     `json:"contract"`
		FormDigest string                     `json:"formDigest"`
		Principals map[string]Principal       `json:"principals"`
		Subjects   map[string]ExtraSubject    `json:"subjects"`
		Holes      map[string]json.RawMessage `json:"holes"`
		AuthoredAt *time.Time                 `json:"authoredAt,omitempty"`
	}{r.Contract, r.FormDigest, principals, subjects, holes, r.AuthoredAt})
}

// decodeFill strictly decodes one fill's {"kind","model"} envelope; a variant that nests fills decodes
// them through its own UnmarshalJSON.
func decodeFill(raw []byte, what string) (Fill, error) {
	return decodeSum(raw, what, newFillForKind)
}

// decodeFillMap decodes a map of fills (a record's holes, a choice's holes, a setup call's inputs),
// naming the key whose fill does not decode.
func decodeFillMap(raws map[string]json.RawMessage, what string) (map[string]Fill, error) {
	out := make(map[string]Fill, len(raws))
	for _, k := range slices.Sorted(maps.Keys(raws)) {
		f, err := decodeFill(raws[k], what+" "+strconv.Quote(k))
		if err != nil {
			return nil, err
		}
		out[k] = f
	}
	return out, nil
}

// marshalFill writes one fill's envelope; a nil fill answers nothing and is refused.
func marshalFill(f Fill) (json.RawMessage, error) {
	if f == nil {
		return nil, errors.New("a nil fill answers nothing")
	}
	return MarshalFill(f)
}

// marshalFillMap writes a map of fills as envelopes, always an object.
func marshalFillMap(fs map[string]Fill) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(fs))
	for k, f := range fs {
		raw, err := marshalFill(f)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", k, err)
		}
		out[k] = raw
	}
	return out, nil
}

// MarshalJSON writes the choice with its own holes as envelopes.
func (c Choose) MarshalJSON() ([]byte, error) {
	holes, err := marshalFillMap(c.Holes)
	if err != nil {
		return nil, fmt.Errorf("choice %s: %w", c.Option, err)
	}
	return json.Marshal(struct {
		Option string                     `json:"option"`
		Holes  map[string]json.RawMessage `json:"holes"`
	}{c.Option, holes})
}

// UnmarshalJSON decodes the choice, its own holes through their envelopes.
func (c *Choose) UnmarshalJSON(raw []byte) error {
	var aux struct {
		Option string                     `json:"option"`
		Holes  map[string]json.RawMessage `json:"holes"`
	}
	if err := decodeStrictJSON(raw, &aux); err != nil {
		return err
	}
	holes, err := decodeFillMap(aux.Holes, "option "+strconv.Quote(aux.Option)+" hole")
	if err != nil {
		return err
	}
	*c = Choose{Option: aux.Option, Holes: holes}
	return nil
}

// MarshalJSON writes the setup call with its inputs and its expect as envelopes.
func (c SetupCall) MarshalJSON() ([]byte, error) {
	inputs, err := marshalFillMap(c.Inputs)
	if err != nil {
		return nil, fmt.Errorf("setup call %s: %w", c.Op, err)
	}
	expect, err := marshalFill(c.Expect)
	if err != nil {
		return nil, fmt.Errorf("setup call %s expect: %w", c.Op, err)
	}
	return json.Marshal(struct {
		Op     string                     `json:"op"`
		As     *string                    `json:"as,omitempty"`
		Inputs map[string]json.RawMessage `json:"inputs"`
		Expect json.RawMessage            `json:"expect"`
	}{c.Op, c.As, inputs, expect})
}

// UnmarshalJSON decodes the setup call, its inputs and its expect through their envelopes.
func (c *SetupCall) UnmarshalJSON(raw []byte) error {
	var aux struct {
		Op     string                     `json:"op"`
		As     *string                    `json:"as"`
		Inputs map[string]json.RawMessage `json:"inputs"`
		Expect json.RawMessage            `json:"expect"`
	}
	if err := decodeStrictJSON(raw, &aux); err != nil {
		return err
	}
	inputs, err := decodeFillMap(aux.Inputs, "setup call "+aux.Op+" input")
	if err != nil {
		return err
	}
	expect, err := decodeFill(aux.Expect, "setup call "+aux.Op+" expect")
	if err != nil {
		return err
	}
	*c = SetupCall{Op: aux.Op, As: aux.As, Inputs: inputs, Expect: expect}
	return nil
}

// MarshalJSON writes the environment list, each step as its envelope.
func (e Env) MarshalJSON() ([]byte, error) {
	steps, err := marshalEach(e.Steps, MarshalEnvStep)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Steps []json.RawMessage `json:"steps"`
	}{steps})
}

// UnmarshalJSON decodes the environment list through each step's envelope.
func (e *Env) UnmarshalJSON(raw []byte) error {
	var aux struct {
		Steps []json.RawMessage `json:"steps"`
	}
	if err := decodeStrictJSON(raw, &aux); err != nil {
		return err
	}
	steps, err := decodeEach(aux.Steps, "env step", newEnvStepForKind)
	if err != nil {
		return err
	}
	*e = Env{Steps: steps}
	return nil
}

// MarshalJSON writes a browser step's actions, each as its envelope.
func (a UIActions) MarshalJSON() ([]byte, error) {
	items, err := marshalEach(a.Items, MarshalUIAction)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Items []json.RawMessage `json:"items"`
	}{items})
}

// UnmarshalJSON decodes a browser step's actions through each one's envelope.
func (a *UIActions) UnmarshalJSON(raw []byte) error {
	var aux struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := decodeStrictJSON(raw, &aux); err != nil {
		return err
	}
	items, err := decodeEach(aux.Items, "UI action", newUIActionForKind)
	if err != nil {
		return err
	}
	*a = UIActions{Items: items}
	return nil
}

// MarshalJSON writes what the user is shown, each observable as its envelope.
func (o UIObservations) MarshalJSON() ([]byte, error) {
	items, err := marshalEach(o.Items, MarshalUIObservable)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Items []json.RawMessage `json:"items"`
	}{items})
}

// UnmarshalJSON decodes what the user is shown through each observable's envelope.
func (o *UIObservations) UnmarshalJSON(raw []byte) error {
	var aux struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := decodeStrictJSON(raw, &aux); err != nil {
		return err
	}
	items, err := decodeEach(aux.Items, "UI observable", newUIObservableForKind)
	if err != nil {
		return err
	}
	*o = UIObservations{Items: items}
	return nil
}

// marshalEach writes each value of a sum list as its envelope, always an array; a nil value is refused.
func marshalEach[T comparable](vs []T, marshal func(T) ([]byte, error)) ([]json.RawMessage, error) {
	var zero T
	out := make([]json.RawMessage, 0, len(vs))
	for i, v := range vs {
		if v == zero {
			return nil, fmt.Errorf("item %d is nil", i)
		}
		raw, err := marshal(v)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, nil
}

// decodeEach strictly decodes a sum list, each item through its envelope.
func decodeEach[T any](raws []json.RawMessage, what string, factory func(string) (T, bool)) ([]T, error) {
	out := make([]T, 0, len(raws))
	for i, r := range raws {
		v, err := decodeSum(r, fmt.Sprintf("%s %d", what, i), factory)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// ---- readOnly from the designed call chain (ISS-033-1) ----

// systemByNormalizedID indexes the committed System's components by scenario.Normalize of their id,
// the spelling a derived stimulus carries.
func systemByNormalizedID(p *Project) map[string]Component {
	out := map[string]Component{}
	sys, ok := scenarioCommittedModel[*System](p, KindSystem)
	if !ok {
		if sys, ok = p.SystemDesign.Model.(*System); !ok || sys == nil {
			return out
		}
	}
	for _, c := range sys.Components {
		out[scenario.Normalize(c.ID)] = c
	}
	return out
}

// recordedOpReadOnly is the recorded readOnly flag of operation op on the contract filed under the
// key that normalizes to normalizedKey; false when no such contract or operation is recorded.
func recordedOpReadOnly(p *Project, normalizedKey, op string) bool {
	best, found := "", false
	for k := range p.ServiceContracts {
		if scenario.Normalize(k) == normalizedKey && (!found || k < best) {
			best, found = k, true
		}
	}
	if !found {
		return false
	}
	for _, o := range p.ServiceContracts[best].Interface.Operations {
		if o.Name == op {
			return o.ReadOnly
		}
	}
	return false
}

// ManagerOpsReadOnly derives, for every operation of the Manager component managerID, whether it
// only observes, from the designed call chain and not from its name. The Manager's contract must
// already be in p.ServiceContracts. Each stimulus of the derived scenarios that enters the Manager
// and resolves one of its operations opens a segment: the call stimuli From the Manager that follow
// it, until the next actor stimulus or the next call into the Manager. An operation is read-only
// iff it opens at least one segment (callers of the same operation drawn side by side share one),
// every segment has at least one call, and every call is into an
// Engine, or into a ResourceAccess or Utility operation whose RECORDED contract flags it read-only.
// It fails closed: a call into a Manager, a Client or a component the System does not name, a call
// whose label resolves no operation, a callee with no recorded contract (the derivation drops such
// a call, so the views are consulted too) and an operation on no path are all writes.
func ManagerOpsReadOnly(p *Project, managerID string) (map[string]bool, error) {
	ds, err := ManagerOpsDerivation(p, managerID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ds))
	for op, d := range ds {
		out[op] = d.ReadOnly
	}
	return out, nil
}

// ManagerOpDerivation is one Manager operation's derived readOnly flag (ManagerOpsReadOnly) and, for
// a write, Why: the first segment that made it one.
type ManagerOpDerivation struct {
	ReadOnly bool
	Why      *ManagerReadOnlyConflict
}

// ManagerReadOnlyConflict is an operation a Manager's contract authors readOnly that its designed call
// chain derives a write (ManagerOpsDerivation): where the segment that made it a write was opened, and
// why it is one. The record refuses it: a Manager's readOnly is derived from the views, so the designer
// either drops the flag or amends the view the cause names.
type ManagerReadOnlyConflict struct {
	Manager  string
	Op       string
	UseCase  string // "" when the operation is on no derived path
	Scenario string
	Node     string // the node of the stimulus that entered the Manager
	Cause    string
}

func (e *ManagerReadOnlyConflict) Error() string {
	where := "it is on no path of the derived scenarios (no dynamic view draws a call to it)"
	if e.UseCase != "" {
		where = fmt.Sprintf("in use case %s (scenario %s), the call into %s at node %s %s", e.UseCase, e.Scenario, e.Op, e.Node, e.Cause)
	}
	return fmt.Sprintf("Manager %s authors %s readOnly, but its designed call chain derives a write: %s. A Manager's readOnly is derived "+
		"from its dynamic views, never taken as authored: drop readOnly from %s if it changes state, or amend that view so every call it "+
		"makes after %s is a read (an Engine, or a ResourceAccess or Utility read)", e.Manager, e.Op, where, e.Op, e.Op)
}

// ManagerOpsDerivation is ManagerOpsReadOnly with, for each write, the segment that made it one.
func ManagerOpsDerivation(p *Project, managerID string) (map[string]ManagerOpDerivation, error) {
	in, err := ScenarioInputOf(p)
	if err != nil {
		return nil, err
	}
	all, err := scenario.Derive(in)
	if err != nil {
		return nil, fmt.Errorf("deriving the scenarios of Manager %q: %w", managerID, err)
	}
	w := &managerWalk{p: p, in: in, mgr: scenario.Normalize(managerID), owned: map[string]bool{},
		byID: systemByNormalizedID(p), verdicts: map[string]*opVerdict{}}
	for key, c := range in.Contracts {
		if scenario.Normalize(key) == w.mgr || (c.FacetOf != "" && scenario.Normalize(c.FacetOf) == w.mgr) {
			w.owned[scenario.Normalize(key)] = true
		}
	}
	for _, s := range all {
		w.walk(s)
	}
	out := map[string]ManagerOpDerivation{}
	for key, c := range in.Contracts {
		if !w.owned[scenario.Normalize(key)] {
			continue
		}
		for _, op := range c.Ops {
			out[op.Name] = w.verdicts[op.Name].derivation(managerID, op.Name)
		}
	}
	return out, nil
}

// derivation is the operation op's derivation from its verdict v (nil: on no path).
func (v *opVerdict) derivation(managerID, op string) ManagerOpDerivation {
	if v != nil && v.opened > 0 && v.ok {
		return ManagerOpDerivation{ReadOnly: true}
	}
	why := &ManagerReadOnlyConflict{Manager: managerID, Op: op}
	if v != nil && v.why != nil {
		c := *v.why
		c.Manager = managerID
		why = &c
	}
	return ManagerOpDerivation{Why: why}
}

// opVerdict is what the segments of one Manager operation have shown so far, and the first segment
// that made it a write.
type opVerdict struct {
	opened int
	ok     bool
	why    *ManagerReadOnlyConflict
}

// managerWalk reads the derived scenarios for one Manager's segments.
type managerWalk struct {
	p        *Project
	in       scenario.Input
	mgr      string          // Normalize of the Manager's component id
	owned    map[string]bool // Normalize of the keys of the Manager's contract family
	byID     map[string]Component
	verdicts map[string]*opVerdict
}

// walk reads one scenario's stimuli in order, opening and closing segments. A segment's downstream
// is the Manager and every Engine it calls, transitively: their calls are the segment's calls. A
// stimulus from anything else (a sibling client's own call into a Utility, drawn in the same step)
// belongs to another flow and leaves the segment open. Only an un-called event, the next call into
// the Manager, or an actor's stimulus into the segment's own client family closes it: the client that
// entered the Manager (or the actor, when it called the Manager itself). An actor's stimulus into
// another client is an alternative client of the same step, drawn interleaved (RUN-053:
// actor→todo-api, todo-api→ListTodos, actor→todo-mcp-tools, …), and never ends another client's
// segment. A segment the next alternative of its own alternation closes at once is no evidence at all
// (finish, closedBySibling).
func (w *managerWalk) walk(s scenario.Scenario) {
	var seg *managerSegment
	for i := range s.Stimuli {
		st := &s.Stimuli[i]
		from := scenario.Normalize(st.Input.From)
		switch {
		case w.owned[st.Input.To]:
			if seg != nil && seg.calls == 0 && seg.op == st.Input.Op {
				// Sibling clients drawn side by side each call the same operation: one
				// segment, the calls the Manager makes after them.
				continue
			}
			w.finish(s, seg, st)
			seg = nil
			if st.Input.Op != "" {
				seg = &managerSegment{op: st.Input.Op, ok: true, openNode: st.Node, client: from,
					alternation: st.Input.Alternation, openIdx: i, down: map[string]bool{w.mgr: true}}
			}
		case st.Input.From == "" || w.in.Actors[st.Input.From]:
			if seg.otherFamily(st) {
				continue // an alternative client's entry: another family's flow
			}
			w.finish(s, seg, st)
			seg = nil
		case seg != nil && seg.down[from]:
			w.count(seg, st)
		}
	}
	w.finish(s, seg, nil)
}

// otherFamily reports whether the actor's (or event's) stimulus st enters another client family than
// the open segment's: an actor's entry into a client other than the one that entered the Manager.
// An un-called event is no family's.
func (seg *managerSegment) otherFamily(st *scenario.Stimulus) bool {
	return seg != nil && st.Input.From != "" && seg.client != scenario.Normalize(st.Input.From) && seg.client != scenario.Normalize(st.Input.To)
}

// count adds the segment's call st: a write keeps why, and an Engine joins its downstream.
func (w *managerWalk) count(seg *managerSegment, st *scenario.Stimulus) {
	seg.calls++
	if !managerCallReadOnly(w.p, w.byID, st.Input) && seg.ok {
		seg.ok = false
		seg.write = fmt.Sprintf("calls %s.%s, which is not a read", st.Input.To, cmp.Or(st.Input.Op, "(an unresolved label)"))
	}
	if w.byID[st.Input.To].Kind == CompEngine {
		seg.down[st.Input.To] = true
	}
}

// finish counts a closed segment, if there is one, against its operation, and keeps the first
// segment that makes the operation a write, with why.
//
// A segment closed by its next sibling (closedBySibling) is neither counted nor a write: the op is one
// alternative of a drawn call naming several (scenario.InputEv.Alternation), laid out one stimulus per op,
// and the calls the path draws after the call are the taken alternative's, not this one's. It is the
// segment testplan's closedBySibling owes no effect, so the two walks agree.
func (w *managerWalk) finish(s scenario.Scenario, seg *managerSegment, closer *scenario.Stimulus) {
	if seg == nil || seg.closedBySibling(s, closer) {
		return
	}
	v := w.verdicts[seg.op]
	if v == nil {
		v = &opVerdict{ok: true}
		w.verdicts[seg.op] = v
	}
	v.opened++
	cause := ""
	switch {
	case seg.calls == 0:
		cause = "makes no call before the next stimulus closes it"
		if closer != nil {
			cause = fmt.Sprintf("makes no call before %s→%s at node %s closes it", closer.Input.From, closer.Input.To, closer.Node)
		}
	case !seg.ok:
		cause = seg.write
	case managerSegmentUncontracted(w.in, seg.down, s, seg.openNode, closer):
		cause = "draws a call to a callee with no recorded contract"
	}
	if cause == "" {
		return
	}
	v.ok = false
	if v.why == nil {
		v.why = &ManagerReadOnlyConflict{Op: seg.op, UseCase: s.UseCase, Scenario: s.ID, Node: seg.openNode, Cause: cause}
	}
}

// closedBySibling reports whether closer, the stimulus closing seg, is the stimulus right after the one
// that opened it on s and the next alternative of the same alternation: the segment holds no call.
func (seg *managerSegment) closedBySibling(s scenario.Scenario, closer *scenario.Stimulus) bool {
	return seg.alternation != "" && closer != nil && seg.openIdx+1 < len(s.Stimuli) &&
		closer == &s.Stimuli[seg.openIdx+1] && closer.Input.Alternation == seg.alternation
}

// managerSegment is the calls one Manager operation's stimulus makes before the next stimulus that
// is not its own (see walk).
type managerSegment struct {
	op       string
	calls    int
	ok       bool
	write    string // why ok went false: the first call that is not a read
	openNode string
	client   string // Normalize of the caller that entered the Manager: the segment's client family
	// alternation is the opening stimulus's Alternation ("" for a call naming one op), and openIdx its
	// index on the scenario's stimuli (closedBySibling).
	alternation string
	openIdx     int
	down        map[string]bool // Normalize of the Manager and the Engines its segment has reached
}

// managerCallReadOnly reports whether one call a Manager makes only observes.
func managerCallReadOnly(p *Project, byID map[string]Component, ev scenario.InputEv) bool {
	if ev.Op == "" {
		return false
	}
	switch byID[ev.To].Kind {
	case CompEngine:
		return true
	case CompResourceAccess, CompUtility:
		return recordedOpReadOnly(p, ev.To, ev.Op)
	case CompManager, CompClient, CompResource:
		return false
	}
	return false
}

// managerSegmentUncontracted reports whether the views draw a call from the Manager, in the path
// nodes of a segment, to a callee with no recorded contract. The derivation opens no stimulus for
// such a call, so without this look the segment would read as shorter than the design draws it.
func managerSegmentUncontracted(in scenario.Input, down map[string]bool, s scenario.Scenario, openNode string, closer *scenario.Stimulus) bool {
	from := slices.Index(s.Path, openNode)
	if from < 0 {
		return true
	}
	to := len(s.Path)
	if closer != nil {
		if closer.Node == openNode {
			to = from + 1
		} else if at := slices.Index(s.Path[from:], closer.Node); at >= 0 {
			to = from + at
		}
	}
	nodes := map[string]bool{}
	for _, n := range s.Path[from:to] {
		nodes[n] = true
	}
	for _, v := range in.Views {
		if v.UseCaseID != s.UseCase {
			continue
		}
		for _, step := range v.Steps {
			if !nodes[step.NodeID] {
				continue
			}
			for _, c := range step.Calls {
				if !down[scenario.Normalize(c.From)] || in.Actors[c.To] {
					continue
				}
				if _, ok := scenario.FamilyOps(in, c.To); !ok {
					return true
				}
			}
		}
	}
	return false
}

// browserReadOnly derives each operation of a browser surface: read-only iff the Manager operations
// it fans into (the surface's calls into a Manager in the view where an actor calls it, the actor's
// request and the surface's call being drawn in one step as often as in two) are at least one and all flagged read-only in the Manager's recorded contract. A fan-out call that
// resolves no operation, or reaches a Manager with no recorded contract, is a write.
func browserReadOnly(p *Project, in scenario.Input, c *Component) map[string]bool {
	byID := systemByNormalizedID(p)
	self := scenario.Normalize(c.ID)
	seen := map[string]bool{}
	ok := map[string]bool{}
	for _, v := range in.Views {
		var calls []scenario.Call
		for _, step := range v.Steps {
			calls = append(calls, step.Calls...)
		}
		fan := surfaceFanOutReadOnly(p, in, byID, self, calls)
		for _, call := range calls {
			if scenario.Normalize(call.To) != self || !in.Actors[call.From] {
				continue
			}
			names, err := scenario.ClientOps([]string{call.Label})
			if err != nil {
				continue
			}
			for _, op := range names {
				if !seen[op] {
					seen[op], ok[op] = true, true
				}
				ok[op] = ok[op] && fan
			}
		}
	}
	return ok
}

// surfaceFanOutReadOnly reports whether the surface's calls into Managers within one view are at
// least one and all read-only.
func surfaceFanOutReadOnly(p *Project, in scenario.Input, byID map[string]Component, self string, step []scenario.Call) bool {
	reached := 0
	for _, call := range step {
		if scenario.Normalize(call.From) != self || byID[scenario.Normalize(call.To)].Kind != CompManager {
			continue
		}
		ops := scenario.ClientManagerOps(in, self, []scenario.Call{call})
		if len(ops) == 0 {
			return false
		}
		for _, m := range ops {
			if !recordedOpReadOnly(p, scenario.Normalize(m.Contract), m.Op) {
				return false
			}
			reached++
		}
	}
	return reached > 0
}

// refreshBrowserFlags rewrites, in place, only the readOnly flags of the recorded contracts of one
// browser surface's family (filed under key or owned by it).
func refreshBrowserFlags(p *Project, key string, readOnly map[string]bool) {
	for name, sc := range p.ServiceContracts {
		if name != key && sc.Component != key {
			continue
		}
		ops := slices.Clone(sc.Interface.Operations)
		changed := false
		for i := range ops {
			want, known := readOnly[ops[i].Name]
			if known && ops[i].ReadOnly != want {
				ops[i].ReadOnly, changed = want, true
			}
		}
		if changed {
			sc.Interface.Operations = ops
			p.ServiceContracts[name] = sc
		}
	}
}

// RefreshBrowserReadOnly re-derives the readOnly flag of every recorded browser contract from the
// Manager contracts recorded now, touching nothing else: recording a Manager can change what a
// surface that reaches it observes, and RecordBrowserContract only runs when a UI design is recorded.
func RefreshBrowserReadOnly(p *Project) error {
	sys, ok := p.SystemDesign.Model.(*System)
	if !ok || sys == nil {
		return nil
	}
	in, err := ScenarioInputOf(p)
	if err != nil {
		return err
	}
	for i := range sys.Components {
		c := &sys.Components[i]
		if !isBrowserSurface(c) {
			continue
		}
		key, _ := ContractKeyFor(*c)
		refreshBrowserFlags(p, key, browserReadOnly(p, in, c))
	}
	return nil
}
