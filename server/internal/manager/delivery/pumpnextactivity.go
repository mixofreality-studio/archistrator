package delivery

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/mixofreality-studio/archistrator/server/internal/resourceaccess/projectstate"
	"github.com/mixofreality-studio/archistrator/server/internal/utility/messagebus"
)

// ===========================================================================
// PumpNextActivityWorkflow — op 2.1's execution: the project's ONE pump,
// {projectId}:nextActivity (pumpWorkflowID). Started — or joined — by
// ExecuteNextActivity (Begin / MCP) and by PumpSweepWorkflow's 30s Schedule fan-out.
//
// STAGE 4b2 CHANGED ITS SHAPE. It used to select ONE activity, start a child and
// BLOCK on child.Get until that child reached its terminal, then ContinueAsNew to
// pick the next one — a strictly serial cascade, one pump RUN per dispatched
// activity. It now selects EVERY eligible activity, starts a child for each, and
// PARKS on a workflow.Selector over {the child futures, lease requests, finish
// signals, the pause channel, a reconcile timer}. Exactly ONE workflow, not two:
// the queue is the pump.
//
// WHAT THE PUMP SERIALISES IS ADMISSION, NOT WORK — AND THE SCOPE IS ONE PUMP CHAIN,
// NOT THE PROJECT. At most one activity holds the MAIN-WRITE LEASE at a time WITHIN a
// single pump's continue-as-new chain. That is the true bound and it is narrower than
// this header used to claim, because LeaseHolder lives in pumpState/pumpInput and a
// ContinueAsNew payload is the only thing it survives. The child takes the lease
// immediately before its merge tail and gives it up at its terminal; the pump never
// learns what a merge is.
//
// WHAT HAPPENS AT A CHAIN BOUNDARY, stated plainly because it is the ORDINARY case and
// not an exotic one. Any pump run that ENDS while a lease is held exits holding it: a
// pause that lands while the run is parked (pumpPark → paused → pumpLoop returns), or any
// error return. (A child failure stopping the cascade — G-P12 — no longer ends the run: since
// FIX-003 it HALTS it, parked under the same id, lease state intact; see pumpHalt.) Thirty
// seconds later the sweep starts a FRESH chain with LeaseHolder == nil and an empty Started. Child A is
// meanwhile still inside its merge tail — which holds a HUMAN approval gate, so "still
// there an hour later" is normal — and the new chain knows nothing of it: it dispatches
// D, D asks, D is granted, and A and D write main at once. NOTHING IN THIS FILE PREVENTS
// THAT. What prevents DAMAGE there is the SECOND mechanism, unchanged and exactly the
// state this wave started from: the per-activity CAS and applyMutationOnBranchFiles'
// dedup + version guard + ref-CAS, which serialise per ROW. Row-level and main-level are
// TWO mechanisms, and conflating them is how an earlier ruling put the merge in the pump,
// which spec §10 forbids. Widening the lease past a chain would mean durable admission
// state outside the pump — a different design, not a fix to this one.
//
// A LEASE REQUEST FROM A CHILD THIS CHAIN NEVER STARTED — one that predates a restart, or
// one DispatchActivityTask's reopen arm started directly — is ADOPTED when this wake-up's
// own read backs it (the id is in the committed plan and its row is in flight; see
// pumpGrantLease), because Temporal does not authenticate a signaler and the row is the
// fact the pump can establish for itself. A request nothing backs is dropped, and
// requestMainWriteLease's bounded wait then expires into an UNLEASED merge tail, held by the
// row-level mechanism alone.
//
// WHAT THE PUMP DOES NOT DO: the merge. The child's merge tail is three things — a
// variance loop with a HUMAN hold (runWalkMerge), a credential re-mint with merge
// preconditions (mergeGated) and N slot commits (commitDesignArtifacts) — and
// moving them up would put a gate, an escalation inbox and a gate ledger in the
// pump. That is the god-workflow arriving by the back door, one wave after seven
// workflows were deleted to avoid exactly that.
//
// ON READ AMPLIFICATION, stated so nobody re-derives it wrong: the 27 whole-aggregate
// reads an earlier draft claimed this change collapses were 27 RUNS (one ContinueAsNew
// per dispatch), and a single long-lived pump STILL RE-READS ON EVERY WAKE-UP —
// because the CHILD writes head-state and the frontier genuinely moves, so deriving
// the frontier from carried in-memory state is stale by construction. The read-count
// win is the BATCHED plan read, and that is a later wave's. This change buys
// parallelism and a non-blocking façade, not fewer reads.
// ===========================================================================

// pumpInput is the start (and ContinueAsNew) payload for PumpNextActivityWorkflow.
//
// IT IS ALSO pumpState's wire form, which is why every member is JSON-serialisable and
// BOUNDED. The old one-field input had the unbounded-history property for free; this one
// owes it, and Test_Pump_ContinueAsNewPayloadIsBoundedByThePlan is where the debt is
// collected — a field added without a stated bound fails that test.
//
// THE BOUND: Started holds at most one id per activity in the committed plan (30 on this
// repo), Carried at most one finish and one lease request per activity, and the lease is
// ONE activity. There is no per-EVENT accumulation anywhere in it, which is the property
// that matters: a cascade of any length carries the same shape.
type pumpInput struct {
	ProjectID ProjectID
	// OperatorDriven is RETIRED for new pumps (plan B1.7). It marked a pump the operator
	// started (Begin), which used to ignore the RECORDED pause — the de-facto resume
	// before ResumeProject existed. No caller sets it any more, and a pump on
	// pump-honors-recorded-pause v2 ignores it: the recorded pause binds every pump, and
	// ResumeProject clears it. The field stays only so that an in-flight pump's
	// ContinueAsNew input and a history recorded at v1 still decode and replay (v1 keeps
	// its exemption). Retire it with the version markers after the drain. Explicit pause
	// SIGNALS are honoured regardless.
	OperatorDriven bool
	// Started is every activity THIS pump chain has EVER dispatched, finished or not. It
	// exists independent of the lease and it is NOT an optimisation: see pumpStartFrontier
	// for the measurement that makes it load-bearing.
	//
	// WHY "EVER" AND NOT "IN FLIGHT". A child start is idempotent on its id only while the
	// execution is RUNNING; once it closes, the same id starts a SECOND execution. So a
	// frontier pass that ran against a head-state read taken before a just-finished child's
	// row landed would re-dispatch an activity that is already done — a second walk over one
	// row. One pump chain dispatches one activity at most once, and this is where that is
	// remembered.
	Started []ActivityID
	// Finished is the subset of Started this pump knows to be over. In-flight is the
	// difference, and it is computed rather than stored so the two can never disagree.
	Finished []ActivityID
	// LeaseHolder is the one activity holding the main-write lease, or nil. AT MOST ONE,
	// EVER — that is the invariant the whole queue exists for.
	LeaseHolder *ActivityID
	// LeaseEpoch is bumped on every grant. A child that was revoked and re-granted
	// underneath itself must be able to refuse a stale grant, and the epoch is how.
	LeaseEpoch int64
	// LeaseGrantedAt is workflow.Now at the grant, for the deadline check.
	LeaseGrantedAt *time.Time
	// Carried is what the pre-ContinueAsNew drain found. See pumpDrainBeforeContinue.
	Carried []pumpCarriedSignal
	// Halt is the pump's DURABLE STOP (FIX-003), or nil. It rides ContinueAsNew because the
	// pump's own execution is the one place a halt can still be written when the project
	// store is what refused the failing activity's write. Bounded: one halt, and its Failed
	// list holds at most one id per activity in the committed plan.
	Halt *pumpHalt `json:"halt,omitempty"`
}

// pumpHalt is a halted pump's memory of WHY it stopped, and it is the whole of FIX-003.
//
// THE DEFECT IT ENDS (bench run 2026-10-17, 57 identical failures in 28 minutes). Stopping
// the cascade used to mean RETURNING AN ERROR, and nothing else. The only durable facts that
// kept a fresh chain from re-dispatching were head-state rows — and a child whose OpenActivity
// birth was refused by the store has no row, and a failWalk whose own write was refused leaves
// none either. Thirty seconds later the sweep, which has no memory of how the last run ended,
// started a fresh chain under the same id, which dispatched the same activity into the same
// refusal: a restart loop that recorded nothing anywhere anyone could read.
//
// SO THE STOP IS A PARK, NOT A RETURN. The pump keeps its workflow id (so the sweep's start is
// "already started" and skips the project), keeps servicing its siblings' lease requests and
// finish reports (a halt must not starve another child's merge tail), and dispatches nothing
// until an operator resumes it through ResumeProject — the one way back, shared with the
// operator pause. A head-state write does NOT resume it: an unrelated write would re-dispatch
// the activity into the same refusal and rebuild a bounded loop.
//
// WHAT LOSES IT: terminating, resetting or draining the pump execution. The drain runbook
// (docs/bugs) says to read every pump's haltState before a drain.
type pumpHalt struct {
	ActivityID ActivityID `json:"activityId"`
	Cause      string     `json:"cause"`
	HaltedAt   time.Time  `json:"haltedAt"`
	// HeadVersion is the head-state version the halting wake-up read: the store's position
	// when the pump stopped, for the operator comparing it with the store's position now.
	HeadVersion projectstate.Version `json:"headVersion"`
	// Failed is every activity the pump judged broken while halted, the halting one first. A
	// resume hands each back to the frontier: an activity whose failure was never recorded
	// has no row, so the frontier re-selects it, and one that gave up is re-armed by ResumeProject
	// first. A failed merge tail's row is neither: it stays until an operator re-opens it.
	Failed []ActivityID `json:"failed"`
}

// toContract is the halt as the contract carries it.
func (h *pumpHalt) toContract() *PumpHalt {
	if h == nil {
		return nil
	}
	return &PumpHalt{ActivityID: h.ActivityID, Cause: h.Cause, HaltedAt: h.HaltedAt, Failed: append([]ActivityID(nil), h.Failed...)}
}

// The two kinds of signal a pump run can be holding when it continues as new. Plain
// strings rather than a typed enum: they cross a JSON boundary in pumpCarriedSignal and
// the vocabulary is closed at two, so a named-int would buy an encode/decode rule and no
// safety.
const (
	pumpCarriedFinish       = "finish"
	pumpCarriedLeaseRequest = "leaseRequest"
)

// pumpCarriedSignal is one message that arrived on a run that is about to ContinueAsNew.
// The SDK DISCARDS a buffered signal at the boundary, so a run that continues must drain
// what it holds and put it here; the next run replays them before it computes anything.
type pumpCarriedSignal struct {
	Kind       string                       `json:"kind"`
	ActivityID ActivityID                   `json:"activityId"`
	Outcome    projectstate.ActivityOutcome `json:"outcome,omitempty"`
}

// activityLeaseRequest is the child → pump ask for the main-write lease.
type activityLeaseRequest struct {
	ActivityID ActivityID `json:"activityId"`
}

// activityLeaseGrant is the pump → child answer. Epoch is what makes a stale grant
// refusable: the pump bumps it on every grant, so a child can tell the grant it asked for
// from one issued to a successor after the pump decided the child was gone.
type activityLeaseGrant struct {
	ActivityID ActivityID `json:"activityId"`
	Epoch      int64      `json:"epoch"`
}

// activityFinishedSignal is the child → pump report that an activity's walk reached a
// terminal the platform RECORDED. It releases the lease if the activity held one.
//
// IT IS NOT SENT BY failWalk, and that asymmetry is the whole of how G-P12 survives for a
// child whose future this run does not hold — see pumpReconcile.
type activityFinishedSignal struct {
	ActivityID ActivityID                   `json:"activityId"`
	Outcome    projectstate.ActivityOutcome `json:"outcome,omitempty"`
}

// pumpLeaseSignal is the constraint pumpReceiveSignal decodes into: the three lease-channel
// payloads and nothing else. It is a closed union rather than `any` so that a fourth signal
// kind cannot be routed through this decoder without being named here.
type pumpLeaseSignal interface {
	activityLeaseRequest | activityLeaseGrant | activityFinishedSignal
}

// pumpReceiveSignal decodes one message off a lease channel, and it exists because the
// obvious code was WRONG ON THE WIRE — measured on a real dev server, not reasoned about.
//
// THE DEFECT IT FIXES (stage 4b2 Task 14). All three lease messages are delivered through
// messageBus.deliverSignal, which hands the Temporal client raw []byte and therefore encodes
// them as binary/plain. The SDK's ByteSlicePayloadConverter can only assign such a payload to
// a *[]byte, so ReceiveChannel.Receive into a STRUCT fails, and a failed assign is not an
// error a workflow can see: the SDK logs "Corrupted signal received on channel X" and DROPS
// the message. The first capture of pump-dispatch-then-quiesce recorded exactly that —
//
//	ERROR Deserialization error. Corrupted signal received on channel activityLeaseRequested.
//	  WorkflowType constructionPumpNextActivity
//	  Error payload item 0: type *delivery.activityLeaseRequest: type is not *[]byte
//	DEBUG NewTimer WorkflowID shape-p:activity:C-ONE Duration 2h0m0s
//
// — every child arming activityLeaseGrantWaitBudget and the pump never seeing a request. The
// whole main-write lease was INERT end to end: no request reached the pump, no grant reached
// a child, no finish reached the pump. It failed open every time (which is why nothing else
// caught it: the tails ran unleased on the row-level mechanism, exactly as the restart path
// is documented to), and it cost two hours of workflow time per activity.
//
// THIS FILE ALREADY KNEW. pumpPauseRequested decodes the pause channel into `any` for this
// precise reason and says so — "a struct target would drop the former; `any` accepts both" —
// and the lease channels were written against the same transport without inheriting it.
//
// SO: receive into `any` (which the converter serves for BOTH wire forms) and normalise.
// json/plain — a struct signalled directly, which every test environment and no production
// caller produces — arrives as map[string]any; binary/plain arrives as []byte. Both are
// re-decoded into the typed message. Deterministic: json.Marshal sorts map keys, and a
// receive-plus-decode emits no workflow command at all, which is why this change cannot move
// a recorded command sequence and the eight post-4b1 child fixtures stay green.
//
// A PAYLOAD THAT DECODES INTO NEITHER IS DROPPED, and that is the opposite of the pause
// channel's rule on purpose: an undecodable PAUSE still counts as a pause because the channel
// NAME carries the operator's intent, whereas a lease message whose ACTIVITY ID cannot be
// read names nobody — granting or releasing on it would be acting on a message the pump
// cannot attribute. The caller logs the drop.
// It reports (decoded, present). The two answers are SEPARATE because the drain loop needs
// them to be: "nothing left on this channel" ends the loop, while "one message taken and
// dropped" must not — a drain that stopped on an undecodable message would leave the
// decodable ones behind it to be discarded at the ContinueAsNew boundary, which is the exact
// loss rule 2 exists to prevent.
func pumpReceiveSignal[T pumpLeaseSignal](ctx workflow.Context, ch workflow.ReceiveChannel, out *T) (decoded, present bool) {
	var raw any
	if !ch.ReceiveAsync(&raw) {
		return false, false
	}
	return pumpDecodeSignal(ctx, raw, out), true
}

// pumpReceiveSignalBlocking is pumpReceiveSignal for a selector callback, where the message
// is already known to be there and Receive is the required read. It reports false on a
// payload it cannot attribute, having consumed it.
func pumpReceiveSignalBlocking[T pumpLeaseSignal](ctx workflow.Context, ch workflow.ReceiveChannel, out *T) bool {
	var raw any
	ch.Receive(ctx, &raw)
	return pumpDecodeSignal(ctx, raw, out)
}

func pumpDecodeSignal[T pumpLeaseSignal](ctx workflow.Context, raw any, out *T) bool {
	var b []byte
	switch v := raw.(type) {
	case []byte:
		b = v
	case map[string]any:
		m, err := json.Marshal(v)
		if err != nil {
			workflow.GetLogger(ctx).Error("pump: a lease-channel payload could not be re-encoded; dropping it", "err", err.Error())
			return false
		}
		b = m
	default:
		workflow.GetLogger(ctx).Error("pump: a lease-channel payload arrived in an unreadable wire form; dropping it")
		return false
	}
	if err := json.Unmarshal(b, out); err != nil {
		workflow.GetLogger(ctx).Error("pump: a lease-channel payload could not be decoded; dropping it", "err", err.Error())
		return false
	}
	return true
}

// pumpDispatch is THIS pump RUN's synchronous dispatch decision, surfaced to the
// façade via the queryPumpDispatch Query so ExecuteNextActivity can return the run's
// outcome (dispatched X, or quiescent) WITHOUT blocking on the background cascade. A
// caller that joined an already-running pump reads that run's decision, not a fresh one
// of its own. Decided flips true the moment this run reaches its decision point —
// quiescent (pause / no-project / nothing eligible) or a dispatched frontier — which is
// BEFORE the selector park below; until then the façade keeps polling.
type pumpDispatch struct {
	Decided    bool `json:"decided"`
	Dispatched bool `json:"dispatched"`
	// ActivityIDs is the WHOLE frontier this run started, in declaration order.
	ActivityIDs []ActivityID `json:"activityIds,omitempty"`
	// Halt is set, with Decided and not Dispatched, while the pump is HALTED: the caller that
	// joined it gets the halt at once instead of polling a decision that will never come.
	Halt *PumpHalt `json:"halt,omitempty"`
}

// pumpPaceInterval is the short durable wait between the pump's loop ITERATIONS — a
// workflow.Sleep, NOT time.Sleep. It used to pace the continue-as-new self-cascade; it now
// paces the wake-up loop, and it guards the same failure: a wake-up that resolves to "re-read,
// nothing changed" must not spin, because each iteration builds a durable read Activity and a
// fresh timer. The first iteration is NOT paced — a Begin must reach its decision point
// without a second of latency in front of it.
const pumpPaceInterval = 1 * time.Second

// pumpReconcileInterval is the tick. It is a RECONCILE, not a poll: see pumpReconcile.
// 30 s matches the sweep's cadence deliberately — the sweep is the pump's own restart
// backstop, so a fact that costs at most one tick here costs at most one sweep there.
const pumpReconcileInterval = 30 * time.Second

// pumpLeaseDeadline is how long a lease may be held before the pump asks whether its
// holder is still alive. It is NOT a revocation timeout: a live holder is RENEWED. Ten
// minutes is far above a merge tail that is going well and far below a human hold, which
// is exactly why the deadline cannot be allowed to revoke on its own — see pumpCheckLease.
const pumpLeaseDeadline = 10 * time.Minute

// pumpHistoryBudget is the pump's own ceiling, below the server's, and it is the ONLY
// reason this workflow continues as new any more. The old pump continued once per
// dispatched activity; this one parks, so its history grows with wake-ups (one timer per
// 30 s, one event per signal) rather than with dispatches. The same shape and the same
// number the child uses (deliveryActivityHistoryBudget), for the same reason.
const pumpHistoryBudget = 4000

// pumpLivenessProbeEpoch is the epoch at or below which a CHILD refuses a grant, and it is
// 0 because no genuine grant can ever carry it: pumpDeliverGrant bumps LeaseEpoch before it
// delivers, so every real grant carries at least 1.
//
// EXACTLY ONE SIGNAL THE PUMP SENDS CARRIES IT, and this comment has now said three
// different things about that. It said "a grant at 0 is a probe"; fix round 1 (F4) corrected
// it to NO SIGNAL EVER CARRIES IT, which was true because the pump sent none; and stage 4b3
// Task 7 made the original claim true by writing the one sender — pumpProbeStaleInFlight,
// the zombie probe. The rule the constant states is exactly what makes that probe safe, so
// the two are one fact read from both ends.
//
// THE HOLDER'S PROBE STILL USES THE REAL EPOCH, and that is not an inconsistency: it is the
// difference between the two probes. pumpCheckLease re-delivers the HOLDER'S OWN grant at
// st.LeaseEpoch because that probe is a RENEWAL — a live holder that reads it sees the grant
// it already has, which is the whole reason the deadline does not revoke. The zombie probe
// has no grant to renew: its target asked for nothing, so any epoch above 0 would be a lease
// handed to a child that never asked, buffered on its activityLeaseGranted channel and
// consumed at its merge tail. Both probes' only observable is the DELIVERY's answer —
// NotFound means the execution is gone.
//
// What this constant IS, therefore: a child-side FLOOR, read at exactly one site —
// requestMainWriteLease's `grant.Epoch <= pumpLivenessProbeEpoch` arm in deliveryactivity.go
// — where it refuses the zombie probe, and a zero-valued or replayed grant envelope with it.
const pumpLivenessProbeEpoch int64 = 0

// pumpState is what a run of the pump knows. Everything in it rides ContinueAsNew through
// pumpInput, plus the two things that cannot: the futures of children started in THIS run,
// and the per-run blocked set.
type pumpState struct {
	Started        []ActivityID
	Finished       []ActivityID
	LeaseHolder    *ActivityID
	LeaseEpoch     int64
	LeaseGrantedAt *time.Time
	Carried        []pumpCarriedSignal
	// Halt is the durable stop; see pumpHalt. Non-nil means HALTED: no frontier is started.
	Halt *pumpHalt

	// requests is the queue of unanswered lease asks, in arrival order. It is NOT carried
	// as its own member: an unanswered request blocks ContinueAsNew outright (rule 1), so
	// the only way one reaches the boundary is through the drain, and the drain puts it in
	// Carried.
	requests []ActivityID

	// futures are the children THIS run started, by activity id. They are the run's direct
	// line to Temporal's execution state — ordering, the error channel (G-P12), liveness
	// and guaranteed delivery, all four of child.Get's affordances, for children of this
	// run. A child that predates a ContinueAsNew has none, which is what pumpReconcile is
	// for.
	futures map[ActivityID]workflow.ChildWorkflowFuture

	// blocked is the set of activity ids whose plan defect this RUN has already recorded.
	// Without it the frontier loop would re-record the same verdictBlocked every pass:
	// RecordActivityFailed takes the activity out of NotStarted in the STORE, but this run
	// holds a snapshot read before the write.
	blocked map[string]bool

	// vanished is the set of activity ids whose EXECUTION a delivery answered NotFound for —
	// the pump's one positive fact that a child is gone. It is a note for the NEXT
	// pumpReconcile and NOT a terminal: see markVanished.
	vanished map[ActivityID]bool

	// probeCursor rotates pumpProbeStaleInFlight's ONE probe per tick across the futureless
	// in-flight ids. It is run-local for the same reason futures, blocked and vanished are,
	// and for one of its own: it is a rotation index, not a fact. Correctness does not depend
	// on it surviving a ContinueAsNew — a fresh run restarts the rotation at the head of a
	// list it re-derives anyway — and carrying it through pumpInput would be a payload change
	// (G-P10) bought for nothing.
	probeCursor int
}

func pumpStateFrom(in pumpInput) *pumpState {
	return &pumpState{
		Started:        append([]ActivityID(nil), in.Started...),
		Finished:       append([]ActivityID(nil), in.Finished...),
		LeaseHolder:    in.LeaseHolder,
		LeaseEpoch:     in.LeaseEpoch,
		LeaseGrantedAt: in.LeaseGrantedAt,
		Halt:           in.Halt,
		futures:        map[ActivityID]workflow.ChildWorkflowFuture{},
		blocked:        map[string]bool{},
		vanished:       map[ActivityID]bool{},
	}
}

// toInput is pumpStateFrom's inverse: the payload the next run resumes from.
func (st *pumpState) toInput(in pumpInput) pumpInput {
	return pumpInput{
		ProjectID:      in.ProjectID,
		OperatorDriven: in.OperatorDriven,
		Started:        append([]ActivityID(nil), st.Started...),
		Finished:       append([]ActivityID(nil), st.Finished...),
		LeaseHolder:    st.LeaseHolder,
		LeaseEpoch:     st.LeaseEpoch,
		LeaseGrantedAt: st.LeaseGrantedAt,
		Carried:        append([]pumpCarriedSignal(nil), st.Carried...),
		Halt:           st.Halt,
	}
}

func pumpHolds(ids []ActivityID, id ActivityID) bool {
	return slices.Contains(ids, id)
}

func (st *pumpState) isStarted(id ActivityID) bool  { return pumpHolds(st.Started, id) }
func (st *pumpState) isFinished(id ActivityID) bool { return pumpHolds(st.Finished, id) }

// inFlight is Started minus Finished, in dispatch order.
func (st *pumpState) inFlight() []ActivityID {
	var out []ActivityID
	for _, s := range st.Started {
		if !st.isFinished(s) {
			out = append(out, s)
		}
	}
	return out
}

// startPending reports whether a child start THIS RUN issued is still unacknowledged: its
// future's GetChildWorkflowExecution() is not ready, so history holds a
// StartChildWorkflowExecutionInitiated with neither a Started nor a StartFailed behind it.
// IsReady emits no command, so asking it never moves a recorded command sequence. See rule
// 1a at pumpContinueAsNew for why a run must not close over such a start.
func (st *pumpState) startPending() bool {
	for _, id := range st.inFlight() {
		if f, ok := st.futures[id]; ok && !f.GetChildWorkflowExecution().IsReady() {
			return true
		}
	}
	return false
}

// idle reports the quiescent condition: nothing in flight, no lease held and no request
// waiting for one.
func (st *pumpState) idle() bool {
	return len(st.inFlight()) == 0 && st.LeaseHolder == nil && len(st.requests) == 0
}

func (st *pumpState) markStarted(id ActivityID) {
	if !st.isStarted(id) {
		st.Started = append(st.Started, id)
	}
}

// forgetStarted hands an activity back to the frontier.
func (st *pumpState) forgetStarted(id ActivityID) {
	drop := func(ids []ActivityID) []ActivityID {
		return slices.DeleteFunc(ids, func(x ActivityID) bool { return x == id })
	}
	st.Started, st.Finished = drop(st.Started), drop(st.Finished)
}

// releaseLease frees whatever MAIN-WRITE ADMISSION this activity holds — the lease itself
// and any request of its own still queued — without declaring the activity over. It is the
// half of markFinished that a finish signal is allowed to do on its own; see applyFinish.
//
// IDEMPOTENT, and that matters rather than being tidy: a release is normally learned TWICE
// — once from the signal and once from the reconcile — and the second must not free a lease
// a SUCCESSOR has since been granted, so it is conditional on the holder still being this
// activity.
func (st *pumpState) releaseLease(id ActivityID) {
	if st.LeaseHolder != nil && *st.LeaseHolder == id {
		st.LeaseHolder, st.LeaseGrantedAt = nil, nil
	}
	reqs := st.requests[:0]
	for _, r := range st.requests {
		if r != id {
			reqs = append(reqs, r)
		}
	}
	st.requests = reqs
}

// markFinished records an activity as OVER: it leaves the in-flight set, its future is
// discharged and any admission it held is released. Only a fact the pump established for
// itself may call this — a resolved future, or the activity's own terminal ROW.
func (st *pumpState) markFinished(id ActivityID) {
	if !st.isFinished(id) {
		st.Finished = append(st.Finished, id)
	}
	delete(st.futures, id)
	st.releaseLease(id)
}

// disownFuture drops the FUTURE of an activity WITHOUT declaring the activity over, and the
// distinction from markFinished is the whole of its reason to exist: the activity is still
// in flight — somebody else's execution is working it — so the pump keeps waiting on it and
// keeps asking its ROW, exactly as it does for a child that predates a ContinueAsNew. Only
// pumpStartWasRefusedToARunningExecution calls it, because a future is the pump's own line
// to a child and nothing else may throw one away.
func (st *pumpState) disownFuture(id ActivityID) {
	delete(st.futures, id)
}

// markVanished is what BOTH NotFound arms of the lease do, and it is deliberately not
// markFinished — which is what they were, and which left G-P12 with two back doors that
// fix round 1 did not close (fix round 2, C1).
//
// THE DEFECT, and it is F1's twin one door along. A child takes the lease in its merge tail
// and then failWalks: failWalk sends NO finish, so the lease stays held, and after
// pumpLeaseDeadline the liveness probe answers NotFound. markFinished then DISCHARGED THE
// FUTURE, pumpReconcile stopped iterating over the id, f.Get was never called, the error was
// swallowed and the run went QUIESCENT with the cascade free to build on a broken
// dependency. A NotFound genuinely IS a fact the pump established for itself, so the LETTER
// of applyFinish's rule was kept — but "the execution is gone" is not "the activity
// SUCCEEDED", and only the future (or the row) can tell those two apart.
//
// SO A VANISHED EXECUTION RELEASES ITS ADMISSION AND NOTHING ELSE. releaseLease is exactly
// what both sites need — the lease must not be held by a corpse, and a gone child's other
// queued asks must not be answered — and the verdict is left to the next pumpReconcile,
// which reads the FUTURE for a child of this run and a FRESH head-state row for one that
// predates a ContinueAsNew. Deferring is not laziness: the row this run already holds was
// read before the child closed, and judging a vanished child off a stale snapshot is how a
// completed activity gets called broken.
//
// AND THE NOTE IS WHY IT IS A SET AND NOT JUST A RELEASE. A child that is gone, holds no
// future here and never recorded a terminal would otherwise sit in inFlight forever — the
// pump would never quiesce and never end. The mark is what lets pumpReconcile answer that
// case instead of waiting on it. It is RUN-LOCAL, like futures and blocked: across a
// ContinueAsNew it degrades to the row-only reconcile that pre-CAN children already get.
func (st *pumpState) markVanished(id ActivityID) {
	st.vanished[id] = true
	st.releaseLease(id)
}

// haltOn is G-P12's verdict made DURABLE (FIX-003): the activity is broken, so the cascade
// stops — by parking, not by returning. The activity is discharged from this run's in-flight
// set (its future is resolved, or it has none) and any admission it held is released, exactly
// as a finish would; what is new is that the pump REMEMBERS the stop, in its own execution,
// where the sweep's restart cannot erase it.
//
// THE FIRST HALT WINS. A second activity found broken while the pump is already halted is
// recorded in Failed — so a resume hands it back to the frontier too — and logged, but it
// does not rewrite the cause the operator is reading.
func (st *pumpState) haltOn(ctx workflow.Context, in pumpInput, id ActivityID, cause string, head projectstate.Version) {
	logger := workflow.GetLogger(ctx)
	st.markFinished(id)
	if st.Halt != nil {
		if !pumpHolds(st.Halt.Failed, id) {
			st.Halt.Failed = append(st.Halt.Failed, id)
		}
		logger.Error("pump: another activity failed while the pump is halted; it is recorded with the halt and the halt's cause is unchanged",
			"projectId", string(in.ProjectID), "activityId", string(id), "haltedOn", string(st.Halt.ActivityID), "err", cause)
		return
	}
	st.Halt = &pumpHalt{ActivityID: id, Cause: cause, HaltedAt: workflow.Now(ctx), HeadVersion: head, Failed: []ActivityID{id}}
	logger.Error("pump: HALTED — the cascade stops on a failed activity and the pump parks until ResumeProject",
		"projectId", string(in.ProjectID), "activityId", string(id), "headVersion", int64(head), "err", cause)
	st.tellChildrenHalted(ctx, in)
}

// changePumpHaltedSignal fences the pump → child halt signal (ISS-028-2). Its DefaultVersion arm
// is the pump that halted without telling anyone, which is what a history recorded before the
// change replays as.
const changePumpHaltedSignal = "delivery-pump-halted-signal"

// pumpHaltedSignal is the pump → child message that the project's pump has halted. It is what a
// sibling's supervision loop reads to stop dispatching: the halt itself lives only in the pump's
// own execution, and a child that is not told keeps spending agent runs that can no longer
// advance the project.
type pumpHaltedSignal struct {
	HaltedOn ActivityID `json:"haltedOn"`
	Cause    string     `json:"cause"`
	HaltedAt time.Time  `json:"haltedAt"`
}

// tellChildrenHalted tells every in-flight child, other than the one the halt names, that the
// pump has halted. It runs ONLY when the halt was just recorded (the first halt wins), in
// dispatch order, and it never changes the halt: a child that has already closed is logged and
// skipped, and any other delivery fault is logged and does not fail the pump — a halt must not
// starve another child's merge tail, and the child's own supervision still ends at its budget.
func (st *pumpState) tellChildrenHalted(ctx workflow.Context, in pumpInput) {
	if st.Halt == nil || workflow.GetVersion(ctx, changePumpHaltedSignal, workflow.DefaultVersion, 1) < 1 {
		return
	}
	logger := workflow.GetLogger(ctx)
	msg := pumpHaltedSignal{HaltedOn: st.Halt.ActivityID, Cause: st.Halt.Cause, HaltedAt: st.Halt.HaltedAt}
	for _, id := range st.inFlight() {
		if id == st.Halt.ActivityID {
			continue
		}
		err := workflow.SignalExternalWorkflow(ctx, deliveryActivityWorkflowID(in.ProjectID, id), "",
			signalPumpHalted, msg).Get(ctx, nil)
		var unknown *temporal.UnknownExternalWorkflowExecutionError
		switch {
		case err == nil:
		case errors.As(err, &unknown) || isNotFound(err):
			logger.Info("pump: an in-flight child had already closed when the halt was announced; skipped",
				"projectId", string(in.ProjectID), "activityId", string(id))
		default:
			logger.Error("pump: the halt could not be announced to an in-flight child; it will run to its own end",
				"projectId", string(in.ProjectID), "activityId", string(id), "err", err.Error())
		}
	}
}

// changePumpDrainHalt fences the drain halt (FIX-016). Its DefaultVersion arm is the pump that
// ended quiescent past an unresolved give-up.
const changePumpDrainHalt = "delivery-pump-drain-halt"

// pumpDrainVerdict is what an idle pump found when it asked whether the network has drained.
type pumpDrainVerdict int

const (
	// pumpDrainQuiescent: nothing to do and nothing owed, or an execution this chain does not
	// hold is still working. The run ends, as it always did; the sweep asks again.
	pumpDrainQuiescent pumpDrainVerdict = iota
	// pumpDrainMoved: the fresher read shows work this run can start.
	pumpDrainMoved
	// pumpDrainHalted: nothing in flight, nothing eligible, and a give-up unresolved.
	pumpDrainHalted
	// pumpNotIdle: the pump is holding work or is already halted, so the question does not arise.
	pumpNotIdle
)

// pumpDrainIfIdle asks pumpDrain only of a running pump with nothing left of its own.
func (wf *csWorkflows) pumpDrainIfIdle(
	ctx workflow.Context, in pumpInput, st *pumpState, snapshot projectstate.Project, dispatch *pumpDispatch, decide *bool,
) (pumpDrainVerdict, error) {
	if st.Halt != nil || !st.idle() {
		return pumpNotIdle, nil
	}
	verdict, err := wf.pumpDrain(ctx, in, st, snapshot, dispatch, decide)
	if err == nil && verdict == pumpDrainQuiescent {
		workflow.GetLogger(ctx).Info("no eligible activity and nothing in flight — cascade quiescent",
			"projectId", string(in.ProjectID))
	}
	return verdict, err
}

// pumpDrain is the product ruling on a give-up (FIX-016), and the place it becomes a halt.
//
// A give-up does not stop the cascade: the activity shows its reason and its blocked dependents
// the moment its row lands, and independent work carries on. What it must not do is leave the
// project reading "running" once nothing can move, which cost RUN-007 ten idle minutes: a
// give-up's dependents stay blocked, so "every activity terminal" never comes.
//
// THE VERDICT IS DERIVED FROM THE ROWS, so it survives everything that loses a pump's state: a
// continue-as-new, a pause that ended the chain, and a sweep's fresh chain all reach the same
// answer. It reads again whenever this chain started anything, because the wake-up's read can
// predate a child's last write. A fresh chain's own read is new enough.
func (wf *csWorkflows) pumpDrain(
	ctx workflow.Context, in pumpInput, st *pumpState, snapshot projectstate.Project, dispatch *pumpDispatch, decide *bool,
) (pumpDrainVerdict, error) {
	if workflow.GetVersion(ctx, changePumpDrainHalt, workflow.DefaultVersion, 1) < 1 {
		return pumpDrainQuiescent, nil
	}
	proj := snapshot
	if len(st.Started) > 0 {
		fresh, err := wf.readProject(ctx, in.ProjectID)
		if err != nil {
			if isReadNotFound(err) {
				return pumpDrainQuiescent, nil
			}
			return pumpDrainQuiescent, err
		}
		proj = fresh
	}
	if wf.pumpCanStartSomething(ctx, st, proj) {
		return pumpDrainMoved, nil
	}
	giveUps := unresolvedGiveUps(proj, haltsOnStops(ctx))
	if len(giveUps) == 0 || anyActivityLive(proj) {
		return pumpDrainQuiescent, nil
	}
	first, row := giveUps[0], proj.ActivityExecution[string(giveUps[0])]
	st.Halt = &pumpHalt{
		ActivityID:  first,
		Cause:       "activity " + string(first) + " gave up (" + row.FailureReason.String() + "): " + row.FailureDetail,
		HaltedAt:    workflow.Now(ctx),
		HeadVersion: proj.Version,
		Failed:      giveUps,
	}
	*dispatch = pumpDispatch{Decided: true, Dispatched: false, Halt: st.Halt.toContract()}
	*decide = false
	st.tellChildrenHalted(ctx, in)
	workflow.GetLogger(ctx).Error("pump: HALTED — the network drained with activities that gave up; only ResumeProject returns them",
		"projectId", string(in.ProjectID), "activityId", string(first), "failed", len(giveUps))
	return pumpDrainHalted, nil
}

// pumpCanStartSomething asks the selection rule what pumpStartFrontier would do with proj.
func (wf *csWorkflows) pumpCanStartSomething(ctx workflow.Context, st *pumpState, proj projectstate.Project) bool {
	sel := wf.nextEligible(proj, pumpEligibilityRule())
	switch sel.Verdict {
	case verdictQuiescent:
		return false
	case verdictBlocked:
		return !st.blocked[sel.BlockedActivityID]
	case verdictDispatch:
	}
	id := ActivityID(sel.Activity.ActivityID)
	return !st.isStarted(id) || pumpRedispatchesRequeue(ctx, st, id, proj)
}

// pumpRedispatchesRequeue reports whether a selected activity this chain already started is one
// an operator re-armed after it finished. Reopening used to wait for the chain to end, and the
// selection stopped at that activity, so independent work waited with it.
func pumpRedispatchesRequeue(ctx workflow.Context, st *pumpState, id ActivityID, proj projectstate.Project) bool {
	if !st.isFinished(id) || !projectstate.RequeuedAfterExit(proj.ActivityExecution[string(id)]) {
		return false
	}
	return workflow.GetVersion(ctx, changePumpDrainHalt, workflow.DefaultVersion, 1) >= 1
}

// absorbGiveUps adds a give-up that landed after the halt to Failed: a sibling can still be
// running when a failed child halts the pump, and the ruling has Failed list all of them.
func (st *pumpState) absorbGiveUps(ctx workflow.Context, proj projectstate.Project) {
	giveUps := unresolvedGiveUps(proj, haltsOnStops(ctx))
	if len(giveUps) == 0 || workflow.GetVersion(ctx, changePumpDrainHalt, workflow.DefaultVersion, 1) < 1 {
		return
	}
	for _, id := range giveUps {
		if !pumpHolds(st.Halt.Failed, id) {
			st.Halt.Failed = append(st.Halt.Failed, id)
		}
	}
}

// isGiveUpReason names the failures only an operator resolves. A Skip records no failure reason,
// so it never counts. The plan-defect reasons do not count either: re-running changes nothing
// until the plan is amended. With stops, an activity that stopped on its own route counts too
// (isStopReason): it ended the activity as surely as a give-up, and nothing re-runs it either.
func isGiveUpReason(r projectstate.FailureReason, stops bool) bool {
	return r == projectstate.VarianceExhausted || r == projectstate.NoProgress || r == projectstate.EscalationTimedOut ||
		(stops && isStopReason(r))
}

// isStopReason names an activity's own terminal stops (RUN-056): a platform gap (a PlatformStop:
// an admitted no-honest-fill claim or dispute, a platform-owned plan blocker, a repeated plan defect
// the platform's derivation owns) and an upstream design defect no route could open. Before them the
// drain never halted on one: RUN-056's C-vetting-engine stopped on a PlatformGap, every pending
// activity depended on it, and the pump reported "cascade quiescent" for 80 minutes.
func isStopReason(r projectstate.FailureReason) bool {
	return r == projectstate.PlatformGap || r == projectstate.UpstreamDesignDefect
}

// changePumpHaltOnStop fences the drain halt on a stop (isStopReason). Its DefaultVersion arm is the
// pump that drained quiescent past one. Deploying it needs a workflow drain.
const changePumpHaltOnStop = "run056-pump-halt-on-stop"

// haltsOnStops is whether this pump's drain counts stops as give-ups (changePumpHaltOnStop).
func haltsOnStops(ctx workflow.Context) bool {
	return workflow.GetVersion(ctx, changePumpHaltOnStop, workflow.DefaultVersion, 1) >= 1
}

// unresolvedGiveUps is every activity of the committed plan whose row holds a give-up (and, with stops,
// a stop), earliest exit first, ties by id, so the halt names the first one on every replay and every
// chain.
func unresolvedGiveUps(proj projectstate.Project, stops bool) []ActivityID {
	var out []ActivityID
	for id, row := range proj.ActivityExecution {
		if !isGiveUpReason(row.FailureReason, stops) {
			continue
		}
		if _, planned := committedActivityItem(proj, id); planned {
			out = append(out, ActivityID(id))
		}
	}
	slices.SortFunc(out, func(a, b ActivityID) int {
		ra, rb := proj.ActivityExecution[string(a)], proj.ActivityExecution[string(b)]
		if ra.CompletedAt != nil && rb.CompletedAt != nil {
			if c := ra.CompletedAt.Compare(*rb.CompletedAt); c != 0 {
				return c
			}
		}
		return strings.Compare(string(a), string(b))
	})
	return out
}

// anyActivityLive reports whether a planned row says an execution is still working: started, with
// no exit and no failure. A chain the sweep started holds no future for it, so this is how "nothing
// in flight" stays true to the ruling for a child that outlived the chain that started it.
func anyActivityLive(proj projectstate.Project) bool {
	for id, row := range proj.ActivityExecution {
		if row.StartedAt == nil || row.CompletedAt != nil || row.FailureReason != projectstate.FailureReasonUnknown {
			continue
		}
		if _, planned := committedActivityItem(proj, id); planned {
			return true
		}
	}
	return false
}

// clearHalt is a resume landing on a halted pump. Every activity the halt judged broken is
// handed back to the frontier — removed from Started and Finished, so this chain may
// dispatch it again — and the row decides, exactly as it does for a fresh chain: ResumeProject
// has already re-armed an activity whose give-up was recorded, and one whose failure the store
// refused has no row, so both are selected again. It reports whether there was a halt.
func (st *pumpState) clearHalt(ctx workflow.Context, in pumpInput) bool {
	if st.Halt == nil {
		workflow.GetLogger(ctx).Info("pump: a resume arrived at a pump that is not halted; nothing to clear",
			"projectId", string(in.ProjectID))
		return false
	}
	failed := st.Halt.Failed
	keep := func(ids []ActivityID) []ActivityID {
		out := ids[:0]
		for _, id := range ids {
			if !pumpHolds(failed, id) {
				out = append(out, id)
			}
		}
		return out
	}
	st.Started, st.Finished = keep(st.Started), keep(st.Finished)
	// A VANISHED MARK IS A VERDICT ON THE EXECUTION THAT WAS GONE, not on the activity. Left
	// set, it would judge the activity's NEXT execution: a re-dispatch whose start is refused
	// to a running execution is adopted (its future disowned), and the vanished arm would then
	// halt the pump on a live child on the very next reconcile, without ever probing it.
	for _, id := range failed {
		delete(st.vanished, id)
	}
	workflow.GetLogger(ctx).Info("pump: RESUMED — the halt is cleared and the activities it held are back on the frontier",
		"projectId", string(in.ProjectID), "haltedOn", string(st.Halt.ActivityID), "returned", len(failed))
	st.Halt = nil
	return true
}

// applyFinish is the whole meaning of a finish signal, and it is deliberately NOT
// markFinished — which is what it used to be, and which cost this file its most important
// guard.
//
// THE DEFECT, MEASURED (fix round 1, F1). finalizeWalk releases the lease from a DEFER that
// fires on EVERY exit from the merge tail, including the ones that then FAIL the execution,
// and that release rides this signal. So a child whose merge tail broke reported a finish
// FIRST and failed SECOND; markFinished deleted its future; pumpReconcile therefore never
// called f.Get, never saw the error, and the run ended QUIESCENT with the cascade free to
// build on a broken dependency. That is G-P12's stated BreaksAs, reached through the one
// message that was supposed to be the guard's friend.
//
// SO A FINISH NEVER DISCHARGES A FUTURE THIS RUN HOLDS. That is not a special case bolted
// on; it is this file's own doctrine finally obeyed — pumpReconcile's header already says
// NO FACT COMES FROM A SIGNAL ALONE and calls the finish "an OPTIMISATION over this
// function and never the source of truth". For a child of this run the FUTURE is the source
// of truth: it carries the error and nothing else does. The signal still earns its place —
// it WAKES the pump, so the lease is free within a workflow task instead of within a
// reconcile tick, and it is the only fact available for a child that predates a
// ContinueAsNew and has no future here.
//
// WHY THE RULE IS NOT KEYED ON THE OUTCOME. ActivityOutcome is {Unknown, Completed,
// Skipped, TakenOver}, and it CANNOT tell a clean give-up (walkTasks' exited arm, which
// reports Unknown and must let the cascade continue past it) from a broken tail (which now
// also reports Unknown — fix round 1, F5). Keying on the outcome would either let the broken
// tail through or stop the cascade on a clean give-up. Keying on "do I hold the future" keys
// the rule to the thing that actually carries the error.
//
// VALIDATION, for pumpGrantLease's reason: Temporal does not authenticate a signaler. An id
// this pump never started is a CLAIM and is logged and dropped. Without this drop
// pumpContinueAsNewCarry's "Finished … a subset of Started" was simply false — a reviewer
// fabricated fifty ids and the pump accepted and carried all fifty.
func (st *pumpState) applyFinish(ctx workflow.Context, in pumpInput, fin activityFinishedSignal) {
	logger := workflow.GetLogger(ctx)
	if !st.isStarted(fin.ActivityID) {
		logger.Error("pump: dropping a finish report for an activity this pump never started",
			"projectId", string(in.ProjectID), "activityId", string(fin.ActivityID),
			"consequence", "the report is ignored; Temporal does not authenticate a signaler, so an unknown id is a claim and not a fact")
		return
	}
	logger.Info("pump: an activity reported its terminal",
		"projectId", string(in.ProjectID), "activityId", string(fin.ActivityID), "outcome", fin.Outcome.String())
	if _, held := st.futures[fin.ActivityID]; held {
		st.releaseLease(fin.ActivityID)
		logger.Info("pump: the main-write lease is free; the child's own future — not this report — is what says the activity is over",
			"projectId", string(in.ProjectID), "activityId", string(fin.ActivityID))
		return
	}
	st.markFinished(fin.ActivityID)
}

func (wf *csWorkflows) PumpNextActivityWorkflow(ctx workflow.Context, in pumpInput) (PumpResult, error) {
	logger := workflow.GetLogger(ctx)

	// The per-run dispatch decision the façade reads synchronously. THE HANDLER IS
	// REGISTERED FIRST, BEFORE ANYTHING THAT CAN BLOCK (guard G-P1), because
	// awaitDispatchDecision polls this Query against the exact run it started or joined: a
	// handler registered late means the poll gets "unknown query" while the pump is inside
	// its first Activity, and the façade falls through to terminalPumpResult — a slow
	// dispatch reported as a closed pump. Registering a handler and reading a captured
	// local emit NO workflow commands.
	var dispatch pumpDispatch
	if err := workflow.SetQueryHandler(ctx, queryPumpDispatch, func() (pumpDispatch, error) {
		return dispatch, nil
	}); err != nil {
		return PumpResult{}, err
	}
	// THE HALT IS READ THE SAME WAY, AND REGISTERED AS EARLY (FIX-003). The halt lives only in
	// this execution — the project store may be the very thing that refused the failure — so
	// the view (and ResumeProject's precondition) can learn it from nowhere else. st is built
	// before the handler can be served, and the handler reads it through this one pointer.
	st := pumpStateFrom(in)
	if err := workflow.SetQueryHandler(ctx, queryPumpHalt, func() (*PumpHalt, error) {
		return st.Halt.toContract(), nil
	}); err != nil {
		return PumpResult{}, err
	}

	// THE FOUR CHANNELS. The pause channel is the one that predates this wave; the lease
	// and finish channels are stage 4b2's, and G-P9's rule — "a signal still buffered on a
	// run that ends in ContinueAsNew is NOT carried into the next run" — was written for
	// one channel and is now true for three.
	//
	// PAUSE GATE (Task 3; pause-delivery co-gate 2026-09-12). PauseProject reaches the pump
	// through the supervision workflow's pause branch (runPauseBranch,
	// projectsupervision.go), which relays it onto this pump's id via
	// messageBus.deliverSignal on the SAME operatorPauseRequested signal name. The channel
	// is checked non-blocking (ReceiveAsync — emits no command, replay-deterministic) at
	// the same three points it always was, and it is now ALSO an arm of the selector, so a
	// pause that lands while the pump is parked wakes it immediately instead of waiting out
	// the tick. Separately, the RECORDED-pause gate quiets a pump on a project whose pause
	// is already recorded. A paused pump goes quiet WITHOUT ContinueAsNew. The resume path
	// is ResumeProject; Begin on a paused project is refused at the façade.
	pauseCh := workflow.GetSignalChannel(ctx, signalOperatorPauseRequested)
	leaseCh := workflow.GetSignalChannel(ctx, signalActivityLeaseRequested)
	finishCh := workflow.GetSignalChannel(ctx, signalActivityFinished)
	// THE RESUME CHANNEL (FIX-003) is ResumeProject's relay onto a HALTED pump. It is the
	// operator's one way back from a halt, as it is from a pause; nothing else clears a halt.
	resumeCh := workflow.GetSignalChannel(ctx, signalOperatorResumeRequested)

	// RULE 3 OF THE CAN RULE, and it runs BEFORE the frontier is computed: a carried finish
	// must be applied before this run decides what is eligible, or the run re-selects an
	// activity whose completion it is holding in its own input.
	st.replayCarried(ctx, in)

	// A HALTED PUMP DOES NOT GO QUIET ON A PAUSE: going quiet ENDS the execution, and the
	// execution is the only place the halt lives. It stays parked — it dispatches nothing
	// either way — and one resume clears both.
	if st.Halt == nil {
		if reason, paused := pumpPausedAtRunStart(pauseCh); paused {
			logger.Info("pump cascade paused by operator signal — going quiet without continue-as-new",
				"projectId", string(in.ProjectID), "reason", reason)
			dispatch = pumpDispatch{Decided: true, Dispatched: false}
			return PumpResult{Dispatched: false}, nil
		}
	}
	return wf.pumpLoop(ctx, in, st, pumpChannels{pause: pauseCh, lease: leaseCh, finish: finishCh, resume: resumeCh}, &dispatch)
}

// pumpChannels is the four signal channels the loop reads, passed as one so the loop's
// signature stays readable and no caller can hand them over in the wrong order.
type pumpChannels struct{ pause, lease, finish, resume workflow.ReceiveChannel }

// replayCarried applies what the previous run drained at its ContinueAsNew boundary. It is
// rule 3 of the drain-and-carry and the reason rules 1 and 2 are worth anything.
func (st *pumpState) replayCarried(ctx workflow.Context, in pumpInput) {
	logger := workflow.GetLogger(ctx)
	for _, c := range in.Carried {
		switch c.Kind {
		case pumpCarriedFinish:
			logger.Info("pump: replaying a finish carried across continue-as-new",
				"projectId", string(in.ProjectID), "activityId", string(c.ActivityID))
			// Through applyFinish, not markFinished, so the unknown-id drop applies here too
			// (fix round 1, F2). This run holds no futures yet — they do not survive a
			// ContinueAsNew — so a carried finish for a started id marks it finished, which is
			// the right answer: for a pre-CAN child the signal and the ROW are all there is.
			st.applyFinish(ctx, in, activityFinishedSignal{ActivityID: c.ActivityID, Outcome: c.Outcome})
		case pumpCarriedLeaseRequest:
			logger.Info("pump: replaying a lease request carried across continue-as-new",
				"projectId", string(in.ProjectID), "activityId", string(c.ActivityID))
			st.requests = append(st.requests, c.ActivityID)
		}
	}
}

// pumpLoop is the pump proper: read, reconcile, start the frontier, grant, then park. It
// is split out of the entry func so the entry func stays the run's setup and this stays
// the queue (gocognit, and they are two different readings).
//
// A HALTED PUMP RUNS THE SAME LOOP WITH THE FRONTIER SWITCHED OFF (FIX-003). It still reads,
// reconciles, grants and parks — so a sibling's merge tail is never starved of its lease and a
// sibling's terminal is still observed — but it starts nothing, never quiesces (returning would
// lose the halt and hand the project back to the sweep's restart), and leaves only through a
// resume or, as any run does, a continue-as-new that carries the halt.
func (wf *csWorkflows) pumpLoop(
	ctx workflow.Context, in pumpInput, st *pumpState, chans pumpChannels, dispatch *pumpDispatch,
) (PumpResult, error) {
	var frontier []ActivityID
	// decide marks the next frontier pass as THIS RUN'S DECISION POINT (G-P8): the first pass,
	// and the first pass after a resume — which is the Begin-equivalent moment of a halted run.
	decide := true
	for iteration := 0; ; iteration++ {
		wake, err := wf.pumpWakeUp(ctx, in, st, chans, iteration, dispatch)
		if err != nil {
			return PumpResult{}, err
		}
		if wake.stop {
			return pumpDispatchedResult(frontier), nil
		}
		if wake.read {
			wf.pumpReconcile(ctx, in, st, wake.proj)
		}

		started, quiet, err := wf.pumpAdvance(ctx, in, st, &wake.proj, chans.pause, dispatch, &decide)
		if err != nil {
			return PumpResult{}, err
		}
		frontier = append(frontier, started...)
		if quiet {
			return pumpDispatchedResult(frontier), nil
		}

		// A wake-up that could not read head-state grants nothing: adoption is decided off that
		// read, and a request it cannot back would be DROPPED. Left queued, it is answered on the
		// next tick that reads.
		if wake.read {
			if err := wf.pumpGrantLease(ctx, in, st, wake.proj); err != nil {
				return PumpResult{}, err
			}
		}

		// QUIESCENCE STILL ENDS THE PUMP (guard G-P6), and it is asked BEFORE the
		// continue-as-new question deliberately: with nothing started, no lease held, no
		// request outstanding and nothing eligible, the run RETURNS. The cascade's own
		// drain-to-quiet is what ends the pump, and a continue here is an infinite pump — one
		// run per second, per project, forever. A HALTED pump is never quiescent: its stop is
		// the park below, which is what keeps the sweep from restarting it.
		verdict, err := wf.pumpDrainIfIdle(ctx, in, st, wake.proj, dispatch, &decide)
		if err != nil {
			return PumpResult{}, err
		}
		// A pump that just halted parks below, exactly as a halt on a failed child does.
		if verdict == pumpDrainQuiescent {
			return pumpDispatchedResult(frontier), nil
		}
		if verdict == pumpDrainMoved {
			continue
		}

		if res, can, err := wf.pumpContinueAsNew(ctx, in, st, chans, frontier); can || err != nil {
			return res, err
		}
		if quiet := wf.pumpParkAndApply(ctx, in, st, chans, dispatch, &decide); quiet {
			return pumpDispatchedResult(frontier), nil
		}
	}
}

// pumpAdvance is one iteration's move on the frontier: a running pump starts every eligible
// activity (pumpStartFrontier) and, at a decision point, publishes what it started; a HALTED
// pump starts nothing and publishes its halt as the decision — the moment it is known, so a
// caller that joins this pump gets the halt at once rather than polling until it falls
// through to terminalPumpResult. It reports what it started and whether the run must go
// quiet here.
func (wf *csWorkflows) pumpAdvance(
	ctx workflow.Context, in pumpInput, st *pumpState, proj *projectstate.Project, pauseCh workflow.ReceiveChannel,
	dispatch *pumpDispatch, decide *bool,
) ([]ActivityID, bool, error) {
	if st.Halt != nil {
		st.absorbGiveUps(ctx, *proj)
		*dispatch = pumpDispatch{Decided: true, Dispatched: false, Halt: st.Halt.toContract()}
		*decide = false
		return nil, false, nil
	}
	started, quiet, err := wf.pumpStartFrontier(ctx, in, st, proj, pauseCh)
	if err != nil {
		return nil, false, err
	}
	if *decide {
		// G-P8. THE DECISION IS RECORDED BEFORE ANY BLOCK, once, after the WHOLE frontier is
		// started and before the selector. The façade's synchronous ExecuteNextActivity reads
		// this Query; a decision recorded after the park is a Begin that hangs for the length of
		// a cascade and then times out at pumpDispatchWaitBudget.
		*dispatch = pumpDispatchDecision(started)
		*decide = false
	}
	return started, quiet, nil
}

// pumpParkAndApply parks (pumpPark) and applies what woke it. A RESUME clears a halt and makes
// the next frontier pass a decision point again. A PAUSE ends a running pump quietly — it
// reports true — but NOT a halted one: going quiet ends the execution the halt lives in, and a
// halted pump dispatches nothing anyway, so it stays parked and one resume clears both.
func (wf *csWorkflows) pumpParkAndApply(
	ctx workflow.Context, in pumpInput, st *pumpState, chans pumpChannels, dispatch *pumpDispatch, decide *bool,
) bool {
	logger := workflow.GetLogger(ctx)
	woke := wf.pumpPark(ctx, in, st, chans)
	switch {
	case woke.resumed:
		if st.clearHalt(ctx, in) {
			*dispatch = pumpDispatch{}
			*decide = true
		}
	case woke.paused && st.Halt != nil:
		logger.Info("pump: a pause arrived at a HALTED pump — it already dispatches nothing, and it stays parked so the halt is kept; one resume clears both",
			"projectId", string(in.ProjectID), "haltedOn", string(st.Halt.ActivityID))
	case woke.paused:
		logger.Info("pump cascade paused while parked — going quiet without continue-as-new",
			"projectId", string(in.ProjectID))
		return true
	}
	return false
}

// pumpWake is what the head of one loop iteration established: whether the run must stop
// here, and whether head-state was read (proj is meaningful only then).
type pumpWake struct {
	proj projectstate.Project
	read bool
	stop bool
}

// pumpWakeUp is the head of one loop iteration: pace, honour a pause, re-read head-state,
// honour a RECORDED pause. It reports the fresh project and whether the run must stop here.
// Split out of pumpLoop for the complexity budget, and the split is along a real seam —
// this is everything that happens BEFORE the run may act on the frontier, which is exactly
// the ordering guards G-P2, G-P3, G-P4 and G-P7 are about.
//
// THE RE-READ IS ON EVERY WAKE-UP, and that is deliberate rather than lazy: the CHILD
// writes head-state, so the frontier genuinely moves underneath this run, and a pump that
// derived eligibility from state it carried in memory would be stale by construction. This
// is the read the batched-plan wave shrinks; it is not a read this wave removes.
//
// A HALTED PUMP NEVER STOPS HERE (FIX-003): not on a pause signal, not on a recorded pause,
// not on a failed read. Each of those used to end the run, and ending the run is exactly
// what erases a halt. A read it cannot make leaves it parked to try again on the next tick.
func (wf *csWorkflows) pumpWakeUp(
	ctx workflow.Context, in pumpInput, st *pumpState, chans pumpChannels, iteration int, dispatch *pumpDispatch,
) (pumpWake, error) {
	logger := workflow.GetLogger(ctx)
	if iteration > 0 {
		// G-P14. THE PACE. An unpaced wake-up loop burns a workflow task, a durable read and
		// a fresh timer per iteration; the constant appeared in ZERO test files before the
		// census. The FIRST iteration is unpaced — a Begin must reach its decision point
		// without a second of latency in front of it.
		if err := workflow.Sleep(ctx, pumpPaceInterval); err != nil {
			return pumpWake{}, err
		}
		if st.Halt == nil {
			if reason, paused := pumpPauseRequested(chans.pause); paused {
				logger.Info("pump cascade paused by operator signal — going quiet without continue-as-new",
					"projectId", string(in.ProjectID), "reason", reason)
				return pumpWake{stop: true}, nil
			}
		}
	}
	proj, err := wf.readProject(ctx, in.ProjectID)
	if err != nil {
		if st.Halt != nil {
			logger.Error("pump: a HALTED pump could not read head-state; it stays parked and reads again on the next tick",
				"projectId", string(in.ProjectID), "haltedOn", string(st.Halt.ActivityID), "err", err.Error())
			return pumpWake{}, nil
		}
		if isReadNotFound(err) {
			// No project state yet — a normal quiet tick, not an error. Returned as an error it
			// would fail the Schedule's child start and log a platform-wide sweep error every
			// 30 s. Every OTHER read error still fails the run.
			if iteration == 0 {
				*dispatch = pumpDispatch{Decided: true, Dispatched: false}
			}
			return pumpWake{stop: true}, nil
		}
		return pumpWake{}, err
	}
	// RECORDED-PAUSE GATE (I2 ruling, 2026-09-12), and it is still BEFORE the frontier: the
	// supervision pause branch RECORDS before it relays, so a pump the sweep restarts inside
	// the relay window sees the recorded pause here and goes quiet — no dispatch, no
	// ContinueAsNew, and no blocked-activity failure record. Placed after the frontier it
	// would still act on it.
	if st.Halt == nil && pumpHonorsRecordedPause(proj) {
		logger.Info("pump honours the recorded operator pause — going quiet without continue-as-new",
			"projectId", string(in.ProjectID), "reason", proj.PauseReason)
		if iteration == 0 {
			*dispatch = pumpDispatch{Decided: true, Dispatched: false}
		}
		return pumpWake{stop: true}, nil
	}
	return pumpWake{proj: proj, read: true}, nil
}

// pumpDispatchDecision renders the frontier as the façade's synchronous answer.
func pumpDispatchDecision(frontier []ActivityID) pumpDispatch {
	d := pumpDispatch{Decided: true, Dispatched: len(frontier) > 0}
	if len(frontier) > 0 {
		d.ActivityIDs = append([]ActivityID(nil), frontier...)
	}
	return d
}

// pumpDispatchedResult is the run's terminal PumpResult: every activity the run started,
// in declaration order.
func pumpDispatchedResult(frontier []ActivityID) PumpResult {
	if len(frontier) == 0 {
		return PumpResult{Dispatched: false}
	}
	return PumpResult{Dispatched: true, ActivityIDs: append([]ActivityID(nil), frontier...)}
}

// pumpStartFrontier starts a child for EVERY eligible activity, not one, and reports what
// it started plus whether the run must go quiet here.
//
// nextEligibleActivity is PURE over the project and returns the FIRST eligible activity in
// declaration order, so one pass is a loop. A start this pass makes against an id another
// tick source already holds is REFUSED rather than collapsed onto (see startActivityChild,
// where the opposite claim stood for two stages); the refusal reaches the cascade boundary
// and is adopted there, so no pass forks a second walk over one activity.
//
// THE LOOP CARRIES ITS OWN STARTED SET, and this is measured rather than defensive. The
// exclusion the selection rule offers is isActivityDispatchable's PumpWroteRow arm, which
// reads r.StartedAt — a field the CHILD stamps in its own first durable write
// (OpenActivity). Within one pass this run holds a snapshot read before any of that, so
// the rule would return the SAME activity forever. Two mechanisms answer it, and both are
// needed: the local row is marked started so a real selection rule advances, and
// pumpState.Started is consulted so a rule that ignores the project at all (every test
// double does) cannot spin.
func (wf *csWorkflows) pumpStartFrontier(
	ctx workflow.Context, in pumpInput, st *pumpState, proj *projectstate.Project, pauseCh workflow.ReceiveChannel,
) (started []ActivityID, quiet bool, err error) {
	logger := workflow.GetLogger(ctx)
	rule := pumpEligibilityRule()
	for {
		sel := wf.nextEligible(*proj, rule)
		switch sel.Verdict {
		case verdictQuiescent:
			// Whether an idle pump ENDS or HALTS is pumpLoop's drain question, asked once below.
			return started, false, nil
		case verdictBlocked:
			if st.blocked[sel.BlockedActivityID] {
				// Already recorded by this run; the snapshot cannot show the write, so stop here
				// rather than record it again.
				return started, false, nil
			}
			if err := wf.pumpRecordBlocked(ctx, in, sel); err != nil {
				return started, false, err
			}
			st.blocked[sel.BlockedActivityID] = true
			// AND THE LOOP CONTINUES, which the serial pump could not do: it returned, so ONE
			// plan defect took the whole frontier down with it. A blocked activity records its
			// failure and the rest of the network is still considered on this same pass.
			markRowBlocked(proj, sel.BlockedActivityID, sel.BlockedFailureReason)
			continue
		case verdictDispatch:
		}
		id := ActivityID(sel.Activity.ActivityID)
		if st.isStarted(id) {
			if !pumpRedispatchesRequeue(ctx, st, id, *proj) {
				// The selection rule handed back something already in flight — the frontier this
				// pass can see is exhausted.
				return started, false, nil
			}
			// An operator re-armed an activity this chain already finished. "One chain, one
			// dispatch" protects against a stale read; a requeue note is not one.
			st.forgetStarted(id)
		}
		// PRE-DISPATCH RE-CHECK (signal check 2). A pause that landed while readProject ran
		// must not dispatch a NEW activity: nothing would cancel it — the pause plan's
		// PipelinesToCancel is empty because InFlightPipelines is never populated. THE BOUND:
		// this honours a pause DELIVERED BEFORE the dispatching workflow task starts. A pause
		// arriving DURING that task is honoured at the drain gate or at the selector.
		if reason, paused := pumpPausedBehindGate(pauseCh); paused {
			logger.Info("pump cascade paused by operator signal before dispatch — going quiet without continue-as-new",
				"projectId", string(in.ProjectID), "activityId", sel.Activity.ActivityID, "reason", reason)
			return started, true, nil
		}
		st.futures[id] = wf.startActivityChild(ctx, in.ProjectID, sel.Activity)
		st.markStarted(id)
		started = append(started, id)
		markRowStarted(ctx, proj, sel.Activity.ActivityID)
	}
}

// markRowStarted stamps the LOCAL snapshot's row so the next call of the selection rule in
// this same pass does not hand back the activity just dispatched. StartedAt is exactly what
// PumpWroteRow reads and exactly what the child is about to write, so the synthesis is the
// truth arriving a few hundred milliseconds early rather than a fiction.
func markRowStarted(ctx workflow.Context, proj *projectstate.Project, activityID string) {
	if proj.ActivityExecution == nil {
		proj.ActivityExecution = map[string]projectstate.ActivityExecution{}
	}
	row := proj.ActivityExecution[activityID]
	row.ActivityID = activityID
	now := workflow.Now(ctx)
	row.StartedAt = &now
	proj.ActivityExecution[activityID] = row
}

// markRowBlocked stamps the LOCAL snapshot's row with the terminal the pump just recorded,
// so the same pass's next selection does not re-pick the activity it has already failed.
func markRowBlocked(proj *projectstate.Project, activityID string, reason projectstate.FailureReason) {
	if activityID == "" {
		return
	}
	if proj.ActivityExecution == nil {
		proj.ActivityExecution = map[string]projectstate.ActivityExecution{}
	}
	row := proj.ActivityExecution[activityID]
	row.ActivityID = activityID
	row.FailureReason = reason
	proj.ActivityExecution[activityID] = row
}

// pumpRecordBlocked is the verdictBlocked write, unchanged in substance.
//
// LOUD, DURABLE, APP-VISIBLE (spec §4.3). The log line alone is the failure mode being
// eliminated — a warning buried in a serve log is how this defect consumed an entire
// benchmark run undetected — so the escalation is the HEAD-STATE record:
// ActivityConstructionFailed is sticky via CoarsePhaseFor, so the operator sees a red node
// carrying its FailureReason and the reason. NOT a returned workflow error: a failed
// Temporal execution is invisible in the console. Recording the terminal also takes the
// activity out of NotStarted, so the next tick considers the rest of the network.
//
// THE RECORD'S OWN ERROR ARM FAILS THE RUN (guard G-P15). G-P5's loudness is not
// best-effort: if the durable record cannot land, the run must not report a clean quiet
// tick, because a blocked frontier with a swallowed write is exactly the silent quiescent
// pump G-P5 exists to end.
//
// verdictBlocked also covers two SIBLING plan defects surfaced by nextEligibleActivity: an
// authored dependency id that names neither a known activity nor a known milestone
// (DependencyUnresolved), or a milestone dependency cycle (DependencyCycle). Each defect
// class is recorded through its OWN FailureReason variant per the ruling that one
// FailureReason covers one repair class; FailureDetail discriminates instances WITHIN a
// class, never between classes.
func (wf *csWorkflows) pumpRecordBlocked(
	ctx workflow.Context, in pumpInput, sel pumpSelection,
) error {
	workflow.GetLogger(ctx).Error("construction pump: activity cannot be dispatched",
		"projectId", string(in.ProjectID),
		"activityId", sel.BlockedActivityID,
		"reason", sel.BlockedReason)
	// activityExecutionAccess's RecordActivityOutcome is the fold of the retired
	// RecordActivityFailed (dct Plan 4 Task 3). The pump writes in the UNREAD posture
	// (NoActivityVersionExpectation): it fails a row no child holds, and the activity it
	// blocks — unclassifiable, or waiting on a dependency that does not resolve — was usually
	// never opened, so the write must BIRTH the row, which only that posture may do.
	_, ferr := wf.applyRowRecovering(ctx, in.ProjectID, func() (projectstate.Version, error) {
		return wf.Acts.ActivityExecutionRecordActivityOutcome(
			ctx, projectstate.ProjectID(in.ProjectID), projectstate.NoActivityVersionExpectation,
			sel.BlockedActivityID, projectstate.ActivityOutcomeUnknown, sel.BlockedFailureReason, sel.BlockedReason,
			railCredEnvelope{}.toProjectState())
	})
	return ferr
}

// ---------------------------------------------------------------------------
// THE LEASE
// ---------------------------------------------------------------------------

// pumpGrantLease answers at most one outstanding request.
//
// THE INVARIANT, AT ITS TRUE SCOPE: at most one activity holds the main-write lease at a
// time WITHIN ONE PUMP CHAIN. LeaseHolder lives in pumpState/pumpInput and survives nothing
// else, so a pump run that ends holding a lease — a pause while parked, any error return —
// hands the project to a fresh chain that starts with
// LeaseHolder nil and an empty Started, while the old holder is still in its merge tail
// behind a human gate. The module header spells that boundary out; the row-level mechanism
// is what holds across it.
//
// WHY A LEASE AND NOT "LET THEM RACE". applyRecovering's bound is
// maxMutateConflictAttempts, and stage 4b1 MEASURED that bound being exhausted by ONE
// coroutine's own writes with no sibling present — the 65-override storm,
// MutateConflictExhausted, an activity killed by an operator pressing a button. Under N
// parallel children each landing 1-5 slot commits plus a ref-CAS against main, exhaustion
// is not a hypothesis.
//
// WHAT THE LEASE DOES NOT REPLACE: the per-activity CAS and applyMutationOnBranchFiles'
// dedup + version guard + ref-CAS stay exactly as they are, and they are what serialise
// per ROW. Row-level and main-level are TWO mechanisms.
//
// VALIDATION, because Temporal does not authenticate a signaler: an id is granted only if
// it is in this pump's Started set, or this pump ADOPTS it (below). Any other id is LOGGED
// AND DROPPED, never granted.
//
// ADOPTION OF A LIVE CHILD THIS PUMP DID NOT START (dct plan 5, r3-carry). An activity's
// execution can be started outside this chain while it runs: DispatchActivityTask's reopen
// arm (reopenForTask — an amendment to a committed design artifact) starts the child
// directly, and a child that predates a pump restart is one too. Dropping such a request
// left the child waiting out requestMainWriteLease's two-hour budget before an UNLEASED
// merge — measured: a requirements amendment made while project design held its M0 gate
// never reached main within a reviewer's session. The request is adopted instead when the
// fact the pump can establish for itself backs the claim: the id is an activity of the
// committed plan this wake-up read AND its row is in flight (not terminal). The adopted id
// joins Started with no future, on exactly the footing of a child that predates a
// ContinueAsNew — reconciled off its row and its finish signal — and the grant itself is
// the liveness check: a delivery that answers NotFound grants nothing (pumpDeliverGrant).
// Every request the plan or the row does not back is still dropped, and its merge tail still
// fails open after the bounded wait.
func (wf *csWorkflows) pumpGrantLease(ctx workflow.Context, in pumpInput, st *pumpState, proj projectstate.Project) error {
	// THE TICK'S TWO LIVENESS QUESTIONS, adjacent, so "at most two deliverSignal Activities
	// per tick" is one readable fact rather than two facts a reader has to add up. Neither is
	// about granting; both are about whether an execution is still there, and the answer to
	// either changes who may be granted below — which is why they run before the grant loop.
	if err := wf.pumpCheckLease(ctx, in, st); err != nil {
		return err
	}
	if err := wf.pumpProbeStaleInFlight(ctx, in, st); err != nil {
		return err
	}
	for st.LeaseHolder == nil && len(st.requests) > 0 {
		id := st.requests[0]
		st.requests = st.requests[1:]
		if !st.isStarted(id) {
			if !pumpAdoptsRequester(ctx, proj, id) {
				workflow.GetLogger(ctx).Error("pump: dropping a main-write lease request for an activity this pump never started",
					"projectId", string(in.ProjectID), "activityId", string(id),
					"consequence", "the request is not granted; Temporal does not authenticate a signaler, so an unknown id is a claim and not a fact")
				continue
			}
			workflow.GetLogger(ctx).Info("pump: adopting a live activity child this pump did not start — its row is in flight in the committed plan",
				"projectId", string(in.ProjectID), "activityId", string(id))
			st.markStarted(id)
		}
		if err := wf.pumpDeliverGrant(ctx, in, st, id); err != nil {
			return err
		}
	}
	return nil
}

// changePumpAdoptLiveRequester fences pumpAdoptsRequester. Its DefaultVersion arm is the
// pre-adoption drop: a pump history that dropped an unknown requester replays the drop,
// while a new execution records v1 and adopts a requester its own read backs.
const changePumpAdoptLiveRequester = "delivery-pump-adopt-live-requester"

// pumpAdoptsRequester reports whether a lease request from id, an activity this pump never
// started, is backed by what this wake-up read: id is an activity of the committed plan and
// its row is in flight — present and not terminal, the shape an execution started outside
// this chain (a reopen, a child predating a restart) leaves.
func pumpAdoptsRequester(ctx workflow.Context, proj projectstate.Project, id ActivityID) bool {
	if workflow.GetVersion(ctx, changePumpAdoptLiveRequester, workflow.DefaultVersion, 1) < 1 {
		return false
	}
	if _, ok := committedActivityItem(proj, string(id)); !ok {
		return false
	}
	row, held := proj.ActivityExecution[string(id)]
	if !held || row.CompletedAt != nil {
		return false
	}
	switch projectstate.CoarsePhaseFor(row, nil) {
	case projectstate.ActivityConstructionRunning:
		return true
	case projectstate.ActivityConstructionNotStarted, projectstate.ActivityConstructionDone,
		projectstate.ActivityConstructionFailed, projectstate.ActivityConstructionCompletedNotLanded:
		return false
	}
	return false
}

// pumpDeliverGrant bumps the epoch and hands the lease over. A grant whose delivery
// answers NotFound is a grant to an execution that is GONE: the lease is NOT handed to a
// corpse (this returns before LeaseHolder is set) and the requester's other queued asks go
// with it — but the activity is NOT declared over here. Whether it succeeded or broke is a
// question only its future or its row can answer; see markVanished.
func (wf *csWorkflows) pumpDeliverGrant(ctx workflow.Context, in pumpInput, st *pumpState, id ActivityID) error {
	epoch := st.LeaseEpoch + 1
	err := wf.pumpSignalChild(ctx, in.ProjectID, id, activityLeaseGrant{ActivityID: id, Epoch: epoch})
	switch {
	case isSignalTargetNotFound(err):
		workflow.GetLogger(ctx).Info("pump: the activity that asked for the lease is already gone; its ask is dropped and the reconcile will say whether it finished or broke",
			"projectId", string(in.ProjectID), "activityId", string(id))
		st.markVanished(id)
		return nil
	case err != nil:
		return err
	}
	now := workflow.Now(ctx)
	st.LeaseEpoch, st.LeaseHolder, st.LeaseGrantedAt = epoch, &id, &now
	workflow.GetLogger(ctx).Info("pump: main-write lease granted",
		"projectId", string(in.ProjectID), "activityId", string(id), "epoch", epoch)
	return nil
}

// pumpCheckLease is the deadline, and it DOES NOT BLINDLY REVOKE.
//
// On expiry the pump asks whether the holder is still alive, by re-delivering its OWN
// grant at its OWN epoch: a signal to a live execution is delivered, and a signal to one
// that has closed answers RA NotFound (messagebus.classifyCommon). The re-delivery is a
// RENEWAL — same epoch, same holder — so a child that happens to read it sees the grant it
// already has.
//
// A LIVE HOLDER THAT IS MERELY SLOW MUST NEVER LOSE ITS LEASE MID-MERGE. The merge tail
// holds a HUMAN approval gate, so "held longer than ten minutes" is a completely ordinary
// state and a naive timeout would revoke exactly the thing the lease exists to protect —
// producing the second concurrent main-writer as the DIRECT consequence of the mechanism
// meant to prevent it. The liveness check is what buys the difference.
func (wf *csWorkflows) pumpCheckLease(ctx workflow.Context, in pumpInput, st *pumpState) error {
	if st.LeaseHolder == nil || st.LeaseGrantedAt == nil {
		return nil
	}
	if workflow.Now(ctx).Sub(*st.LeaseGrantedAt) < pumpLeaseDeadline {
		return nil
	}
	holder := *st.LeaseHolder
	err := wf.pumpSignalChild(ctx, in.ProjectID, holder, activityLeaseGrant{ActivityID: holder, Epoch: st.LeaseEpoch})
	switch {
	case isSignalTargetNotFound(err):
		workflow.GetLogger(ctx).Error("pump: the main-write lease holder's execution has closed; revoking and re-granting at the next epoch — and the reconcile, not this probe, says whether it finished or broke",
			"projectId", string(in.ProjectID), "activityId", string(holder), "epoch", st.LeaseEpoch)
		st.markVanished(holder)
		return nil
	case err != nil:
		return err
	}
	now := workflow.Now(ctx)
	st.LeaseGrantedAt = &now
	workflow.GetLogger(ctx).Info("pump: the lease holder is alive and its lease is renewed, not revoked",
		"projectId", string(in.ProjectID), "activityId", string(holder), "epoch", st.LeaseEpoch)
	return nil
}

// pumpProbeStaleInFlight is the ONE extra liveness probe per tick, and it exists for the one
// activity shape nothing else in this file can see: started before this run's ContinueAsNew
// (so no future), never reached its merge tail (so it never asked for the lease and
// markVanished's two callers — pumpDeliverGrant's NotFound arm and pumpCheckLease's — never
// fire for it), and dead without writing a row. Such an id sits in inFlight() on every tick
// forever: the pump never quiesces, never dispatches past it, and NOTHING GOES RED. The three
// conditions are an intersection, not a union, and every one of them is answered above: a
// child of THIS run has a future, a holder is probed by the lease's own deadline, and a child
// that wrote a terminal row is judged by pumpReconcile off that row.
//
// THERE IS NOW A SECOND WAY TO BE FUTURELESS AND IN FLIGHT, and this probe is what makes it
// safe: an ADOPTED activity, one whose execution another tick source had already started so
// this pump's own start was refused (pumpStartWasRefusedToARunningExecution). Its shape is
// identical — in flight, no future, judged off its row — so it gets the same liveness
// backstop for free, and an adopted execution that dies without recording anything is
// marked vanished here and stops the cascade on the next reconcile rather than parking the
// pump forever.
//
// WHY IT SENDS A GRANT AT pumpLivenessProbeEpoch AND NOT THE HOLDER'S OWN GRANT. Re-delivering
// a real grant to a child that did not ask for one is not a probe, it is a HAZARD: the message
// buffers on activityLeaseGranted, and when that child later reaches requestMainWriteLease it
// consumes the buffered grant and runs its merge tail believing it holds a lease nobody gave
// it — two concurrent main writers, produced by the mechanism that exists to prevent them.
// Epoch 0 is the one value the child is REQUIRED to ignore (deliveryactivity.go's
// `grant.Epoch <= pumpLivenessProbeEpoch` arm in requestMainWriteLease), because
// pumpDeliverGrant bumps LeaseEpoch before every real grant, so no genuine grant can carry it.
// The probe's ONLY observable is the delivery's answer.
//
// ONE PER TICK, ROTATING. Probing every futureless id every tick is N deliverSignal Activities
// per tick on an N-activity plan, which is the objection that killed the earmark's version and
// it was right. The cursor is run-local, like futures and vanished. A 30-activity frontier is
// therefore fully probed within 30 ticks — fifteen minutes, on a rail whose gates wait hours
// for a human — and the cost is at most ONE extra Activity per 30 s tick, beside the holder's.
//
// IT NEVER JUDGES. NotFound marks the id vanished and releases any admission it held (which
// also drops the queued asks of a requester that is gone — the reason this runs BEFORE
// pumpGrantLease's grant loop rather than after it); whether the activity finished or broke is
// pumpReconcile's answer, off a FRESH row. That is markVanished's own rule and this caller
// does not get to bend it. THE COST IS ONE TICK, stated rather than hidden: pumpLoop calls
// pumpReconcile BEFORE pumpGrantLease, so an id marked here on tick k is judged on tick k+1.
// Two ticks to a verdict, against forever.
func (wf *csWorkflows) pumpProbeStaleInFlight(ctx workflow.Context, in pumpInput, st *pumpState) error {
	var candidates []ActivityID
	for _, id := range st.inFlight() {
		if _, hasFuture := st.futures[id]; hasFuture {
			continue // a child of THIS run: its future is the authority
		}
		if st.LeaseHolder != nil && *st.LeaseHolder == id {
			continue // pumpCheckLease already probes the holder, at its own epoch
		}
		if st.vanished[id] {
			continue // already answered; pumpReconcile owes the verdict
		}
		candidates = append(candidates, id)
	}
	if len(candidates) == 0 {
		return nil
	}
	id := candidates[st.probeCursor%len(candidates)]
	st.probeCursor++
	err := wf.pumpSignalChild(ctx, in.ProjectID, id, activityLeaseGrant{ActivityID: id, Epoch: pumpLivenessProbeEpoch})
	switch {
	case isSignalTargetNotFound(err):
		workflow.GetLogger(ctx).Error("pump: an activity started before this run's continue-as-new has no execution; the reconcile will say whether it finished or broke",
			"projectId", string(in.ProjectID), "activityId", string(id))
		st.markVanished(id)
		return nil
	case err != nil:
		return err
	}
	return nil
}

// pumpSignalChild delivers one message to a per-activity child through the GENERATED
// messageBus.deliverSignal invoker — the same invoker relayPauseToPump uses, which is why
// the lease needs NO new ResourceAccess producer and no contract change.
func (wf *csWorkflows) pumpSignalChild(ctx workflow.Context, projectID ProjectID, id ActivityID, grant activityLeaseGrant) error {
	b, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	return wf.Acts.MessageBusDeliverSignal(ctx,
		messagebus.ExecutionID(deliveryActivityWorkflowID(projectID, id)),
		messagebus.SignalName(signalActivityLeaseGranted),
		messagebus.ExecutionPayload{Bytes: b}, nil)
}

// ---------------------------------------------------------------------------
// THE TICK
// ---------------------------------------------------------------------------

// pumpReconcile is the tick, and IT IS A RECONCILE, NOT A POLL: NO FACT COMES FROM A
// SIGNAL ALONE.
//
// The finish signal is an OPTIMISATION OVER THIS FUNCTION and never the source of truth.
// On every wake-up, for each started-and-unfinished activity, the pump asks the two
// sources that are independent of any signal:
//
//   - the FUTURE of a child this run started, which is Temporal's own execution state and
//     carries the error;
//   - the activity's ROW, which the child writes itself (RecordActivityOutcome), for a
//     child that predates a ContinueAsNew and therefore has no future here.
//
// That answers three failure modes at once: a lost signal costs at most one tick; a child
// that dies between finishing and signalling is found terminal in its row; a child that
// dies holding the lease is found gone by the lease's own liveness check and the lease is
// re-granted at epoch+1 — while THE VERDICT ON THAT CHILD IS STILL TAKEN HERE, off its
// future or its row, because "the execution is gone" says nothing about whether it worked
// (fix round 2, C1; see markVanished).
//
// G-P12 AND WHAT IT COSTS TO KEEP IT. A failed child HALTS THE PUMP — that is how a
// cascade STOPS on a broken activity instead of marching down the frontier — and nothing
// in this repo had ever failed a child before the census. For a child of THIS run the
// future carries the error and the guard is preserved exactly. For a child that predates a
// ContinueAsNew there is no future, so this tick must APPLY the same semantics rather than
// merely observe them, and it does: an activity this pump started whose row carries a
// terminal FAILURE and that reported NO finish signal is a child that died in failWalk,
// and the pump halts. THE DEGRADATION IS REAL AND IS WRITTEN DOWN HERE: for such a child
// the cascade stops within one wake-up rather than instantly, and only if the row was
// written — a child killed before it could record anything is invisible to this rule, and
// the liveness probe (pumpProbeStaleInFlight → the vanished arm) is its backstop.
//
// THE STOP IS A PARK, NOT A RETURN (FIX-003). It used to fail the run, and a failed run
// left nothing durable behind when the failure was one the store refused to record — the
// sweep restarted a fresh chain thirty seconds later into the same refusal, 57 times in one
// benchmark run. haltOn keeps the verdict in the pump's own execution instead; see pumpHalt.
//
// AND G-P12 DOES NOT FIRE ON A START THAT WAS REFUSED, which is a different fact wearing
// the same error. "The id was already running" is not a verdict on the activity at all —
// it is the race two tick sources on one project produce — so it is adopted rather than
// raised, and the activity stays in flight to be reconciled off its ROW like any other
// child this run holds no future for. The discrimination is in
// pumpStartWasRefusedToARunningExecution and it is structural: the START and the RUN answer
// on two different futures. A child that ran and failed still stops the cascade.
//
// WHY A TERMINAL FAILURE ROW ALONE IS NOT ENOUGH, and this is the distinction the rule
// turns on: an activity that GIVES UP cleanly (constructionGaveUp / constructionExited)
// also records a failure row, and such a child returns nil so the cascade continues past it,
// halting only when the network drains (pumpDrain, FIX-016). failWalk is the one that returns
// the cause — and it is the one that sends NO finish signal. So "terminal failure row, no finish
// reported" is precisely "the child's own run broke", and nothing else is.
func (wf *csWorkflows) pumpReconcile(ctx workflow.Context, in pumpInput, st *pumpState, proj projectstate.Project) {
	logger := workflow.GetLogger(ctx)
	for _, id := range st.inFlight() {
		if f, ok := st.futures[id]; ok {
			if !f.IsReady() {
				continue
			}
			if err := f.Get(ctx, nil); err != nil {
				if pumpStartWasRefusedToARunningExecution(ctx, f) {
					// NOT THE CHILD'S VERDICT — THE START's. Some other tick source already holds
					// this activity's execution, so there is nothing to walk past: the activity IS
					// being worked, this pump simply does not own the execution doing it. It stays
					// IN FLIGHT with its future dropped, which puts it on exactly the footing of a
					// child that predates a ContinueAsNew — reconciled off its ROW and its finish
					// signal by the arms below — so a terminal FAILURE row still stops the cascade.
					logger.Info("pump: this activity is ALREADY BEING WORKED by an execution this pump did not start — "+
						"adopting it and reconciling off its row rather than stopping the cascade",
						"projectId", string(in.ProjectID), "activityId", string(id))
					st.disownFuture(id)
					continue
				}
				logger.Error("pump: the activity child FAILED — stopping the cascade rather than walking past it",
					"projectId", string(in.ProjectID), "activityId", string(id), "err", err.Error())
				st.haltOn(ctx, in, id, err.Error(), proj.Version)
				continue
			}
			logger.Info("pump: the activity child reached its terminal",
				"projectId", string(in.ProjectID), "activityId", string(id))
			st.markFinished(id)
			continue
		}
		// The ZERO ROW IS READ, not skipped: "started, no future, no row at all" is exactly
		// the shape a child that vanished without recording anything has, and the arm below is
		// the only thing that answers it. A missing row's zero value is Unknown/nil, so the two
		// terminal arms behave as they did when this was guarded by an existence check.
		row := proj.ActivityExecution[string(id)]
		switch {
		case row.FailureReason != projectstate.FailureReasonUnknown:
			// No future, a terminal FAILURE row, and no finish signal ever arrived (a finish
			// removes the id from Started). That is failWalk, one continue-as-new ago.
			logger.Error("pump: an activity started before this run's continue-as-new is terminally failed and never reported a finish — stopping the cascade",
				"projectId", string(in.ProjectID), "activityId", string(id), "failureReason", row.FailureReason.String())
			st.haltOn(ctx, in, id, "activity "+string(id)+" failed before this run and never reported a terminal ("+
				row.FailureReason.String()+")", proj.Version)
		case row.CompletedAt != nil:
			// STILL FINISHED, EVEN WHEN THE TAIL DID NOT LAND (stage 4b3 Task 9). The child is
			// not coming back, and leaving it in flight would wedge the pump on an activity
			// nothing will ever finish. The heal is an operator re-open, not a pump decision, so
			// NOTHING is added to the control flow here — only the log, because a broken tail
			// that reads like an ordinary completion in the pump's own trace is the class of
			// silence this whole task is about.
			//
			// AND IT DOES NOT UNBLOCK ITS DEPENDENTS, which is the half that had to be decided
			// rather than left to follow. markFinished is about THIS PUMP RUN's in-flight set;
			// eligibility is a separate question answered by AllDepsSatisfied over the ROW, and
			// a not-landed row derives completedNotLanded rather than Done, so every dependent
			// stays blocked until the re-open lands the work. "The node is red but the plan
			// advanced" is the worst available outcome and it is ruled out at the derivation,
			// not here.
			if row.TailFailureDetail != "" {
				logger.Error("pump: an activity completed its work and FAILED TO LAND IT; it is finished here and needs a re-open",
					"projectId", string(in.ProjectID), "activityId", string(id), "detail", row.TailFailureDetail)
				st.markFinished(id)
				continue
			}
			logger.Info("pump: an activity started before this run's continue-as-new is complete in head-state",
				"projectId", string(in.ProjectID), "activityId", string(id))
			st.markFinished(id)
		case st.vanished[id]:
			// THE VANISHED ARM (fix round 2, C1). The pump found this execution GONE — a lease
			// delivery answered NotFound — it holds no future for it, and the head-state read at
			// the top of THIS iteration, taken after the execution closed, shows no terminal
			// either way. A closed execution has finished writing, so this is not a race: it is
			// an activity that died without recording an outcome, which is a broken child by
			// every rule this file has. It stops the cascade, and it is also what keeps the pump
			// from waiting on a future that will never resolve.
			logger.Error("pump: an activity's execution is GONE and it recorded no terminal — stopping the cascade",
				"projectId", string(in.ProjectID), "activityId", string(id))
			st.haltOn(ctx, in, id, "activity "+string(id)+"'s execution is gone and it recorded no terminal", proj.Version)
		}
	}
}

// pumpStartWasRefusedToARunningExecution tells "THIS ACTIVITY IS ALREADY BEING WORKED"
// apart from "THIS ACTIVITY RAN AND FAILED", and conflating those two is the one way this
// change could do harm: it would make a genuinely failing activity read as progress.
//
// THE DISCRIMINATION IS STRUCTURAL, NOT TEXTUAL, AND IT DOES NOT LOOK AT THE RUN'S ERROR AT
// ALL. A child workflow has TWO futures carrying two different facts:
// GetChildWorkflowExecution() answers the START, the future itself answers the RUN. Only a
// REFUSED START can put an error on the start future (the SDK's
// scheduledChildWorkflow.handleFailedToStart is its one producer, and it resolves BOTH
// futures with it); a child that started and then failed has a start future holding its
// execution and a NIL error. So the start future alone is the whole question, and reading
// the result error here would be reading one channel for two unrelated facts.
//
// MEASURED RATHER THAN ASSUMED, because it is the arm that could do harm: with this
// function stubbed to `return true`,
// Test_Pump_AChildThatRanAndFailedStopsTheCascadeEvenWhenItsErrorReadsAlreadyStarted goes
// RED — the adopted child is left in flight with nothing that will ever finish it and the
// pump parks to its deadline. (That case also records a second fact worth having: a child's
// own error crosses failure conversion, so a RUN failure cannot even carry the
// already-started TYPE. The guard does not lean on that.)
//
// THE READ EMITS NOTHING. IsReady and a Get on an already-resolved future produce no
// workflow command and cannot block, which is why this fix does not move the pump's
// recorded command sequence and the pump replay fixtures stay green with no version marker.
//
// WHY THE RACE IS NORMAL RATHER THAN EXOTIC: `{projectId}:activity:{id}` HAS TWO STARTERS.
// startSystemDesign (StartProject/Begin) starts the reserved `requirements` activity as a
// ROOT execution through the client with USE_EXISTING, and the pump starts the SAME id as a
// CHILD a moment later — before the child's own first durable write (RecordActivityStarted)
// has landed, so isActivityDispatchable's PumpWroteRow arm has nothing to exclude it by. A
// chain the sweep restarts with an empty Started set is the same race one door along. The
// paid todomvc run died on it one second after launch, having dispatched one of 27.
//
// AND A CHILD START CANNOT JOIN, which is why this is handled rather than prevented at the
// start: workflow.ChildWorkflowOptions (SDK v1.44) has no WorkflowIDConflictPolicy at all —
// WorkflowIDReusePolicy governs only CLOSED executions — so a start against a RUNNING id is
// always refused. Only a CLIENT start (StartWorkflowOptions) can say USE_EXISTING, which is
// what pumpWorkflowID's own start-or-join uses and what the activity child cannot.
func pumpStartWasRefusedToARunningExecution(ctx workflow.Context, f workflow.ChildWorkflowFuture) bool {
	started := f.GetChildWorkflowExecution()
	if !started.IsReady() {
		return false
	}
	startErr := started.Get(ctx, nil)
	return startErr != nil && temporal.IsWorkflowExecutionAlreadyStartedError(startErr)
}

// ---------------------------------------------------------------------------
// THE PARK, AND THE CONTINUE-AS-NEW BOUNDARY
// ---------------------------------------------------------------------------

// pumpParkWake is what woke a park: a PAUSE, a RESUME, or neither (a child, a lease request,
// a finish report, the tick).
type pumpParkWake struct{ paused, resumed bool }

// pumpPark waits for the next thing that can change the answer: a child terminal, a lease
// request, a finish report, a pause, a resume, or the reconcile tick. It reports whether the
// wake-up was a PAUSE or a RESUME.
//
// THE FUTURES ARE ARMS OF THIS SELECTOR, which is what keeps all four of child.Get's
// affordances for children of this run while giving up the one thing that had to go: the
// blocking wait. ORDERING IS REPLACED, NOT PRESERVED — see the note at
// Test_Pump_TheNextSelectionWaitsForTheChildsTerminal.
func (wf *csWorkflows) pumpPark(ctx workflow.Context, in pumpInput, st *pumpState, chans pumpChannels) pumpParkWake {
	tctx, cancelTimer := workflow.WithCancel(ctx)
	defer cancelTimer()
	var woke pumpParkWake
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(chans.pause, func(c workflow.ReceiveChannel, _ bool) {
		var raw any
		c.Receive(ctx, &raw)
		woke.paused = true
	})
	// THE RESUME ARM (FIX-003). Received into `any` for the pause channel's reason: the body
	// carries nothing the pump needs — the channel NAME is the operator's intent — and a
	// struct target would silently drop a binary/plain payload.
	sel.AddReceive(chans.resume, func(c workflow.ReceiveChannel, _ bool) {
		var raw any
		c.Receive(ctx, &raw)
		woke.resumed = true
	})
	sel.AddReceive(chans.lease, func(c workflow.ReceiveChannel, _ bool) {
		var req activityLeaseRequest
		if !pumpReceiveSignalBlocking(ctx, c, &req) {
			return
		}
		st.requests = append(st.requests, req.ActivityID)
	})
	sel.AddReceive(chans.finish, func(c workflow.ReceiveChannel, _ bool) {
		var fin activityFinishedSignal
		if !pumpReceiveSignalBlocking(ctx, c, &fin) {
			return
		}
		st.applyFinish(ctx, in, fin)
	})
	// THE ARM ORDER IS DETERMINISTIC, and it was not (fix round 1, F3). This loop used to
	// range over st.futures, so which arm fired when two futures were ready in one workflow
	// task depended on Go's randomised map iteration — and therefore varied between a run and
	// its own REPLAY. It was benign only because these callbacks emit nothing but a log; the
	// first line of state a callback ever mutates would turn it into a non-determinism panic
	// on the project's ONE pump. st.inFlight() is Started minus Finished in DISPATCH order,
	// which is the same order on every replay.
	for _, id := range st.inFlight() {
		f, ok := st.futures[id]
		if !ok {
			continue
		}
		sel.AddFuture(f, func(workflow.Future) {
			workflow.GetLogger(ctx).Info("pump: a child future is ready", "activityId", string(id))
		})
		// THE START IS AN ARM TOO, while it is unacknowledged (FIX-057): a run that may not
		// continue-as-new over a pending start (rule 1a at pumpContinueAsNew) wakes the moment
		// the start lands, rather than waiting out pumpReconcileInterval. ONLY while it is not
		// ready — an arm on a ready future fires on every park and busy-loops the pump.
		if start := f.GetChildWorkflowExecution(); !start.IsReady() {
			sel.AddFuture(start, func(workflow.Future) {
				workflow.GetLogger(ctx).Info("pump: a child start was acknowledged", "activityId", string(id))
			})
		}
	}
	sel.AddFuture(workflow.NewTimer(tctx, pumpReconcileInterval), func(workflow.Future) {})
	sel.Select(ctx)
	return woke
}

// pumpContinueAsNew is the wave's riskiest ten lines, and they are the only part of it
// that fails SILENTLY.
//
// CONTINUE-AS-NEW ONLY AT ZERO HELD LEASE AND ZERO UNANSWERED REQUEST, AND DRAIN FIRST.
//
// This file has documented the trap since the pause co-gate: "a signal still buffered on a
// run that ends in ContinueAsNew is NOT carried into the next run". That was true for ONE
// channel and it is now true for three. A finish or a lease request lost across the
// boundary is not an error ANYWHERE — the pump simply waits out a lease deadline for an
// activity that already finished, or never re-selects an activity whose finish was the
// thing lost — and pump-singular-per-project means there is no second pump to cover it.
// The blast radius is that the project stops.
//
// So, three rules, and they are one mechanism:
//
//  1. CAN only when LeaseHolder == nil and no lease request is unanswered — the child's own
//     shouldContinueAsNew-at-inflight==0 discipline, one level up. A lease handed over a
//     boundary would be a lease whose holder the next run cannot name;
//     1a. AND only when no child start this run issued is still unacknowledged
//     (startPending, FIX-057). A StartChildWorkflowExecutionInitiated with no Started
//     event behind it is DROPPED by the server when the parent closes — even under
//     PARENT_CLOSE_POLICY_ABANDON, which governs a child that exists, not a start still
//     in flight. RUN-020's history ends 635 StartChildWorkflowExecutionInitiated, 636
//     WorkflowExecutionContinuedAsNew: the child never existed, the next run carried its
//     id in Started with no future and no row, the liveness probe answered NotFound, and
//     the vanished arm halted the project. Waiting here closes the ONLY path to that
//     shape: a refused start resolves on its own future in the same run, and adoption
//     covers already-started. pumpPark arms the start future so the wait is one workflow
//     task, not a reconcile tick; pumpsweep.go waits on the same future for the same
//     reason. (The vanished arm is deliberately NOT a re-dispatch: NotFound cannot tell
//     "never started" from "started, then closed before its first row write", and
//     re-dispatching the latter would loop a child that crashes deterministically.)
//  2. immediately before CAN, ReceiveAsync every channel until empty and put what is found
//     in pumpState.Carried;
//  3. at run start, replay Carried BEFORE the frontier is computed (replayCarried).
//
// The reconcile tick is the backstop for all three, which is why losing one costs a tick
// rather than a project.
func (wf *csWorkflows) pumpContinueAsNew(
	ctx workflow.Context, in pumpInput, st *pumpState, chans pumpChannels, frontier []ActivityID,
) (PumpResult, bool, error) {
	if !pumpShouldContinueAsNew(ctx) || st.LeaseHolder != nil || len(st.requests) > 0 || st.startPending() {
		return PumpResult{}, false, nil
	}
	// A RESUME BUFFERED AT THE BOUNDARY IS APPLIED, NOT DISCARDED (FIX-003). ContinueAsNew
	// drops every buffered signal, and the halt rides the payload — so a resume lost here would
	// leave the next run halted with the operator's resume already spent. Applied now, the
	// next run starts with the halt cleared and the activities it held back on the frontier.
	if pumpResumeRequested(chans.resume) {
		st.clearHalt(ctx, in)
	}
	// DRAIN BEFORE THE HAND-OFF, pause first (the gate this file has always had). A pause
	// that arrived while this run was parked sits in the buffer ContinueAsNew discards, so
	// honour it here: no further child starts. A HALTED pump does not go quiet on it — going
	// quiet ends the execution the halt lives in — and it starts nothing either way.
	if st.Halt == nil {
		if reason, paused := pumpPausedBehindGate(chans.pause); paused {
			workflow.GetLogger(ctx).Info("pump cascade paused by operator signal before continue-as-new — going quiet",
				"projectId", string(in.ProjectID), "reason", reason)
			return pumpDispatchedResult(frontier), true, nil
		}
	}
	st.drainForContinue(ctx, in, chans)
	return PumpResult{}, true, workflow.NewContinueAsNewError(ctx, executionKindPump, st.toInput(in))
}

// drainForContinue is rule 2. It is non-blocking (ReceiveAsync emits no command and is
// replay-deterministic) and it runs until every channel is empty, because "drain one" is
// the same defect with a smaller window.
//
// IT VALIDATES WHAT IT CARRIES (fix round 1, F2). The drain is the OTHER door into
// pumpState.Carried — the selector arms are the first — and it is the door the declared
// bound is paid at, because Carried is what crosses the ContinueAsNew boundary. An id this
// pump never started is dropped here for applyFinish's reason: a signaler Temporal did not
// authenticate is making a claim, and a claim must not be able to grow a payload whose stated
// bound is "the plan's activity count".
func (st *pumpState) drainForContinue(ctx workflow.Context, in pumpInput, chans pumpChannels) {
	logger := workflow.GetLogger(ctx)
	drop := func(kind string, id ActivityID) bool {
		if st.isStarted(id) {
			return false
		}
		logger.Error("pump: dropping a buffered message for an activity this pump never started",
			"projectId", string(in.ProjectID), "activityId", string(id), "kind", kind,
			"consequence", "it is not carried across the continue-as-new; an unknown id is a claim and not a fact")
		return true
	}
	for {
		var fin activityFinishedSignal
		if decoded, present := pumpReceiveSignal(ctx, chans.finish, &fin); present {
			if decoded && !drop(pumpCarriedFinish, fin.ActivityID) {
				st.Carried = append(st.Carried, pumpCarriedSignal{
					Kind: pumpCarriedFinish, ActivityID: fin.ActivityID, Outcome: fin.Outcome})
			}
			continue
		}
		var req activityLeaseRequest
		if decoded, present := pumpReceiveSignal(ctx, chans.lease, &req); present {
			if decoded && !drop(pumpCarriedLeaseRequest, req.ActivityID) {
				st.Carried = append(st.Carried, pumpCarriedSignal{
					Kind: pumpCarriedLeaseRequest, ActivityID: req.ActivityID})
			}
			continue
		}
		return
	}
}

// pumpShouldContinueAsNew is the pump's history ceiling. It is a plain function over the
// SDK's own two accessors with NO injectable budget, exactly as the child's is: the test
// environment exposes SetCurrentHistoryLength, so a case that drives a continue drives the
// PRODUCTION const rather than a smaller number substituted for it.
func pumpShouldContinueAsNew(ctx workflow.Context) bool {
	info := workflow.GetInfo(ctx)
	return info.GetContinueAsNewSuggested() || info.GetCurrentHistoryLength() > pumpHistoryBudget
}

// ---------------------------------------------------------------------------
// THE VERSION FENCES ARE GONE (stage 4b3 Task 3). There were FIVE GetVersion call
// sites over SIX change ids — the header here used to say "five over four", which was
// wrong — and every one existed to keep a pre-change execution's recorded command
// sequence replayable. There are no such executions: the founder has ruled there are no
// production users, and the one drain this release rides kills every {p}:nextActivity
// execution that could hold a recorded marker.
//
// WHAT DID NOT LICENSE THIS, and the distinction matters because the obvious argument is
// the wrong one: a replay fixture does NOT pin a GetVersion rung. Deleting the
// changeDesignActivitiesDispatchable rung left all six pump fixtures GREEN, because the
// SDK tolerates a recorded Version marker the replayed code never asks for; deleting the
// pace Sleep, by contrast, fails 2 of 6 at a named event position. Fixtures pin COMMANDS.
// The four census rows that hung off these arms, and the five …_DefaultVersion_… tests
// that were those rows' ONLY pin, are deleted in this same commit for the same reason —
// an arm that cannot exist needs no guard, and a guard for it is a test nobody can ever
// make fail honestly.
// ---------------------------------------------------------------------------

// pumpPausedBehindGate is a signal pause check (2: pre-dispatch, 3: pre-ContinueAsNew). It
// was named for the GetVersion fence it sat behind — one func, two change ids — and the
// fence is discharged, so the check is all there is: both sites now run on every execution.
func pumpPausedBehindGate(ch workflow.ReceiveChannel) (reason string, paused bool) {
	return pumpPauseRequested(ch)
}

// pumpHonorsRecordedPause reports whether this run must go quiet on the project's RECORDED
// pause. EVERY pump honours it — ResumeProject is the one way back. The three-armed
// GetVersion ladder that used to stand here (no gate / operator-driven exempt / binds every
// pump) is discharged with the other fences; only its last arm was ever reachable on a new
// execution, and it is now the whole rule.
func pumpHonorsRecordedPause(proj projectstate.Project) bool {
	return proj.OperatorPaused
}

// pumpPausedAtRunStart is pause check 1. Its pre-change body received into an
// operatorPauseSignal struct, which silently DROPS a relayed (binary/plain) pause; that arm
// lived behind the pump-pause-decode-any fence and is discharged with it. It was also the
// consumer wire-form rule's one live production exception, so the rule now holds over this
// package with no exception at all.
func pumpPausedAtRunStart(ch workflow.ReceiveChannel) (reason string, paused bool) {
	return pumpPauseRequested(ch)
}

// pumpResumeRequested drains every pending operatorResumeRequested signal, non-blocking, and
// reports whether there was one. Received into `any` for pumpPauseRequested's reason: the
// channel name is the operator's intent and a body is never needed.
func pumpResumeRequested(ch workflow.ReceiveChannel) bool {
	found := false
	for {
		var raw any
		if !ch.ReceiveAsync(&raw) {
			return found
		}
		found = true
	}
}

// pumpPauseRequested drains one pending operatorPauseRequested signal, non-blocking,
// and reports whether a pause was pending (plus its best-effort reason, for the log).
//
// It decodes into `any`, deliberately: ReceiveAsync SILENTLY DISCARDS a signal whose
// payload cannot decode into the target (the SDK logs "Corrupted signal" and moves
// on), and the pump's pause arrives as messageBus.deliverSignal's raw bytes
// (binary/plain — see relayPauseToPump) while a directly-sent operatorPauseSignal
// arrives as JSON. A struct target would drop the former; `any` accepts both.
//
// AN UNDECODABLE PAUSE STILL COUNTS AS A PAUSE (decided, pinned by
// Test_Pump_UndecodablePauseSignal_StillPauses). The channel NAME carries the
// operator's intent; the body only carries a reason for the log. Dropping a pause over
// a malformed body fails OPEN — the cascade keeps dispatching through an operator halt,
// the exact defect this gate exists to prevent — while counting it fails SAFE: the pump
// goes quiet, nothing is lost, and the next Begin resumes. Only the reason is lost.
func pumpPauseRequested(ch workflow.ReceiveChannel) (reason string, paused bool) {
	var raw any
	if !ch.ReceiveAsync(&raw) {
		return "", false
	}
	reason, _ = pauseSignalReason(raw)
	return reason, true
}

// pauseSignalReason normalises ONE operatorPauseRequested payload, whichever wire form it
// arrived in. It is the one decode of that signal name, shared by both of its consumers —
// the pump's pumpPauseRequested above and ProjectSupervisionWorkflow — so the two cannot
// drift apart the way the three lease channels drifted from this file's own pause rule
// (stage 4b2 Task 14) and the way supervision had already drifted by stage 4b3.
//
// THE TWO WIRE FORMS. messageBus.deliverSignal hands the Temporal client raw []byte, which
// the default converter tags binary/plain, and the SDK's ByteSlicePayloadConverter can
// assign such a payload to nothing but a *[]byte — so a concrete-struct receive target
// makes the SDK log "Corrupted signal received on channel operatorPauseRequested" and DROP
// the message, which is not an error a workflow can see. A struct signalled directly
// (PauseProject's SignalWithStartWorkflow, and every test written before 4b3) is json/plain
// and arrives as map[string]any. Receiving into `any` serves BOTH; this reads what came
// back. Deterministic — a receive plus a decode emits no workflow command at all.
//
// `decoded` reports the FACT, never the disposition: both callers deliberately fail SAFE on
// false and say so at their own site, which is the opposite of the lease channels' drop
// rule (pumpDecodeSignal) and must stay visibly opposite.
func pauseSignalReason(raw any) (reason string, decoded bool) {
	switch v := raw.(type) {
	case []byte:
		var sig operatorPauseSignal
		if err := json.Unmarshal(v, &sig); err != nil {
			return "", false
		}
		return sig.Reason, true
	case map[string]any:
		// The reason is read off the map rather than re-marshalled: operatorPauseSignal
		// carries no json tags, so the key is the field name.
		r, _ := v["Reason"].(string)
		return r, true
	default:
		return "", false
	}
}

// pumpEligibilityRule is the selection rule this pump run uses, and there is now only one.
//
// It used to be a TWO-FENCE, THREE-ARM LADDER — eligibleNotStarted for an execution that
// recorded no ledger-partial-resume marker, then eligibleDispatchable for one that recorded
// no design-activities-dispatchable marker, then eligibleWithDesign — because the rungs
// genuinely change WHICH activity a tick picks on state that already exists: this repo's
// committed slot 9 opens with requirements/architecture/projectDesign and none of the three
// has an execution row, so a history that walked past them and dispatched a construction
// activity would, replayed under eligibleWithDesign, select `requirements` and start a
// DIFFERENT child id. Both rungs are discharged with the other fences (see the section
// header): with no pre-change execution left to replay there is no history that recorded a
// lower rung, and a rung nothing can select is a branch that cannot be tested honestly.
//
// Both lower rungs are deleted (dct4): nothing could select them.
func pumpEligibilityRule() eligibilityRule {
	return eligibleWithDesign
}

// startActivityChild starts the child that runs ONE activity and returns its future.
//
// ONE CHILD, ONE ID — deliveryActivityWorkflowID, so at most one execution ever works an
// activity and the façade signals the same id the pump started.
//
// IT IS NOT "IDEMPOTENT", AND THIS COMMENT SAID IT WAS FOR TWO STAGES. The claim was that a
// redundant tick "collapses onto the running child instead of starting a second one", citing
// pumpsweep.go. pumpsweep.go does not rely on any such thing: it HANDLES
// IsWorkflowExecutionAlreadyStartedError explicitly. And no child start can collapse onto a
// running execution — workflow.ChildWorkflowOptions (SDK v1.44) has no
// WorkflowIDConflictPolicy, and WorkflowIDReusePolicy governs only CLOSED executions — so a
// start against a RUNNING id is always REFUSED. The paid todomvc run (2026-10-02) died on
// exactly that, one second in, because the bootstrap's own root start of
// `…:activity:requirements` had won the id. The refusal is recognised and the activity is
// adopted at pumpStartWasRefusedToARunningExecution; what cannot happen here is a join.
//
// PARENT_CLOSE_POLICY_ABANDON: the activity is its own durable execution, independent of
// this pump's continue-as-new chain. Drop it and the pump's own close — every
// ContinueAsNew, every failure — terminates every in-flight activity, silently and
// catastrophically. Pinned STRUCTURALLY (pumpChildOptionsField), not by substring: this
// comment names the constant, so a text search over this file would stay green with the
// assignment itself deleted.
//
// (Stage 4b1 Task 11 fenced this start with changeGenericActivityChild; Task 13 RETIRED
// that fence with the workflow it protected, because a GetVersion marker whose other arm
// names a workflow the build no longer has is worse than no marker — it compiles, records a
// version, and then panics differently.)
func (wf *csWorkflows) startActivityChild(
	ctx workflow.Context, projectID ProjectID, activity constructionActivity,
) workflow.ChildWorkflowFuture {
	id := ActivityID(activity.ActivityID)
	cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID:        deliveryActivityWorkflowID(projectID, id),
		ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_ABANDON,
	})
	workflow.GetLogger(ctx).Info("delivery pump: starting the generic DAG child",
		"projectId", string(projectID), "activityId", activity.ActivityID, "activityType", activity.Type.String())
	return workflow.ExecuteChildWorkflow(cctx, executionKindDeliveryActivity, deliveryActivityInput{
		ProjectID: projectID, ActivityID: id, Activity: activity,
	})
}

// nextEligible resolves the next selection via the injected helper. With no helper
// wired it is a quiet tick — an unwired pump dispatches NOTHING rather than panicking or
// dispatching arbitrarily, fail-safe by construction.
func (wf *csWorkflows) nextEligible(proj projectstate.Project, rule eligibilityRule) pumpSelection {
	if wf.NextEligibleActivity == nil {
		return pumpSelection{Verdict: verdictQuiescent}
	}
	return wf.NextEligibleActivity(proj, rule)
}

// Shared workflow-context helper (used by 3 csWorkflows); lives in its first caller's file per the file-layout standard.
// readProject reads the whole-aggregate head-state through the GENERATED
// designSessionAccess.readProjectOnBranch invoker with branch "" — the RA-side
// empty-branch fallback always reads main (pinned by
// TestDesignSessionAccess_ReadProjectOnBranch_EmptyBranchAlwaysBase,
// projectstate/designsession_test.go). This replaced the last CUSTOM Activity
// (ReadProjectActivity) once the shared projectstate.ProjectEnvelope grew the three
// construction-fidelity sections the pump reads (ActivityConstruction /
// ServiceContracts / ReviewPolicy — B8 follow-up, envelope.go); Decode restores the
// committed Network/ActivityList slots concretely typed, so nextEligibleActivity's
// committed-slot guards and type assertions are served identically to the former
// local codec. Decode is pure JSON reconstruction over the history-recorded activity
// result — deterministic, replay-safe in-workflow.
func (wf *csWorkflows) readProject(ctx workflow.Context, projectID ProjectID) (projectstate.Project, error) {
	env, err := wf.Acts.DesignSessionReadProjectOnBranch(ctx, projectstate.ProjectID(projectID), "")
	if err != nil {
		return projectstate.Project{}, err
	}
	return env.Decode()
}
