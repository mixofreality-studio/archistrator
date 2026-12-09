/** summarize and statusTone (testRunPanelLogic.ts) and expectText (scenarioPresentation.ts), bundled with esbuild, no DOM. */
import { test, before } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync } from 'node:fs';
import { join, dirname } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { build } from 'esbuild';

const root = join(dirname(fileURLToPath(import.meta.url)), '..');
let logic;
let presentation;

before(async () => {
  const dir = join(root, 'node_modules', '.cache', 'scenario-row-test');
  mkdirSync(dir, { recursive: true });
  const out = join(dir, 'logic.mjs');
  await build({
    entryPoints: [join(root, 'src/components/construction/renderers/testRunPanelLogic.ts')],
    outfile: out,
    bundle: true,
    format: 'esm',
    platform: 'node',
    packages: 'external',
    logLevel: 'error',
  });
  logic = await import(pathToFileURL(out).href);
  const presOut = join(dir, 'presentation.mjs');
  await build({
    entryPoints: [join(root, 'src/components/construction/renderers/scenarioPresentation.ts')],
    outfile: presOut,
    bundle: true,
    format: 'esm',
    platform: 'node',
    packages: 'external',
    logLevel: 'error',
  });
  presentation = await import(pathToFileURL(presOut).href);
});

test('summarize counts timeout apart from fail and skip', () => {
  const c = logic.summarize([
    { status: 'pass' },
    { status: 'fail' },
    { status: 'skip' },
    { status: 'timeout' },
    { status: 'timeout' },
    { status: 'unknown' },
  ]);
  assert.deepEqual(c, { pass: 1, fail: 1, skip: 1, timeout: 2 });
});

test('statusTone: timeout is bad, unknown and unrecognised are never good', () => {
  assert.equal(logic.statusTone('pass'), 'good');
  assert.equal(logic.statusTone('fail'), 'bad');
  assert.equal(logic.statusTone('timeout'), 'bad');
  assert.equal(logic.statusTone('skip'), 'neutral');
  assert.equal(logic.statusTone('unknown'), 'neutral');
  assert.equal(logic.statusTone('weird'), 'neutral');
});

test('expectText says each Expect kind the way a reader does', () => {
  assert.equal(presentation.expectText({ kind: 'returns', value: '{"n":1}' }), '{"n":1}');
  assert.equal(presentation.expectText({ kind: 'fails', code: 'NotFound' }), 'fails with NotFound');
  assert.equal(presentation.expectText({ kind: 'fails', code: '' }), 'fails with any error');
  assert.equal(presentation.expectText({ kind: 'succeeds' }), 'succeeds');
});

test('a reply says who it is addressed to, and that it is immediate', () => {
  assert.equal(
    presentation.replyText({ to: 'Shopper', immediate: true }),
    'replies to Shopper (immediate)'
  );
  assert.equal(presentation.replyText({ to: 'Shopper', immediate: false }), 'replies to Shopper');
});

/** A scenario with one stimulus and the lowered plan given, read against no committed model. */
function scenarioWith(lowered) {
  return {
    id: 'UC-1-P1',
    useCase: 'UC-1',
    title: 'UC-1',
    path: ['n1'],
    guards: [],
    stimuli: [
      {
        seq: 2,
        node: 'n1',
        input: {
          kind: 'call',
          from: 'listManager',
          to: 'listAccess',
          op: 'AddItem',
          call: '',
          guard: '',
          via: [],
        },
        replies: [],
      },
    ],
    lowered,
  };
}
const noModels = { system: undefined, decisions: [], contracts: undefined };

test('a lowered step reads a ref input as an arrow to the earlier result, a literal as its value', () => {
  const s = scenarioWith({
    entry: '',
    browser: '',
    setup: [],
    env: [],
    steps: [
      {
        seq: 2,
        operation: 'AddItem',
        principal: 'member',
        inputs: [
          { kind: 'ref', name: 'listId', ref: 's1.result.listId' },
          { kind: 'literal', name: 'title', value: 'Milk' },
        ],
        expect: { kind: 'succeeds' },
        probes: [],
      },
    ],
  });
  const row = presentation.presentScenario(s, 'listAccess', noModels).stimuli[0];
  assert.deepEqual(
    row.inputs.map((i) => [i.name, presentation.inputValueText(i)]),
    [
      ['listId', '← s1.result.listId'],
      ['title', 'Milk'],
    ]
  );
  assert.equal(row.principal, 'member');
});

test('a setup call reads as component.op as its principal, with its inputs and outcome', () => {
  const call = {
    component: 'listAccess',
    operation: 'CreateList',
    as: 'owner',
    inputs: [{ kind: 'ref', name: 'owner', ref: 'setup1.result.id' }],
    expect: { kind: 'succeeds' },
  };
  assert.equal(presentation.setupCallText(call), 'listAccess.CreateList as owner');
  assert.equal(presentation.setupCallText({ ...call, as: '' }), 'listAccess.CreateList');
  assert.equal(presentation.argValueText(call.inputs[0]), '← setup1.result.id');
});

test('every derived skip says why the scenario does not run', () => {
  assert.equal(
    presentation.skipText({ kind: 'waitsOn', blocking: 'S-LIST-ACCESS', component: 'listAccess' }),
    'skipped until S-LIST-ACCESS'
  );
  assert.equal(
    presentation.skipText({ kind: 'noHost', capability: 'mcpAppHost', surface: 'mcp-app' }),
    'skipped: no mcpAppHost host'
  );
  // The platform's own bounded reason (testplan.Incomplete.Reason), never a local copy.
  const reason = 'incomplete plan: 7 unanswered hole(s): a, b, c, d, e, …';
  assert.equal(
    presentation.skipText({
      kind: 'incomplete',
      holes: ['a', 'b', 'c', 'd', 'e', 'f', 'g'],
      reason,
    }),
    reason
  );
});

test('an environment step says what it does, the sticky every refusal included', () => {
  assert.equal(
    presentation.envStepText({ kind: 'advanceClock', duration: '25h' }),
    'advance the clock by 25h'
  );
  const fail = {
    kind: 'failNext',
    component: 'listAccess',
    operation: 'Save',
    code: 'Unavailable',
  };
  assert.equal(
    presentation.envStepText({ ...fail, every: false }),
    'the next call of listAccess.Save fails with Unavailable'
  );
  assert.equal(
    presentation.envStepText({ ...fail, every: true }),
    'every call of listAccess.Save fails with Unavailable, from now on (sticky)'
  );
});

test('a probe says whether it is differential', () => {
  const p = {
    component: 'listAccess',
    operation: 'GetList',
    as: 'member',
    inputs: [],
    expect: { kind: 'succeeds' },
    differential: true,
  };
  assert.equal(presentation.probeText(p), 'listAccess.GetList as member');
  assert.equal(
    presentation.differentialText(p),
    'differential: read before the step too; its answer must not already hold then'
  );
  assert.equal(
    presentation.differentialText({ ...p, differential: false }),
    'read after the step only'
  );
});

test('a browser step reads its gestures and what the user sees, immediate and final page marked', () => {
  assert.equal(
    presentation.gestureText({ action: 'fill', target: 'new-todo', value: 'Milk' }),
    'fill new-todo with “Milk”'
  );
  assert.equal(
    presentation.gestureText({ action: 'click', target: 'add', value: '' }),
    'click add'
  );
  assert.equal(
    presentation.observationText({
      observable: 'text',
      target: 'count',
      value: '1 item',
      immediate: true,
      final: false,
    }),
    'count text is “1 item” · immediate'
  );
  assert.equal(
    presentation.observationText({
      observable: 'visible',
      target: 'list',
      value: '',
      immediate: false,
      final: true,
    }),
    'list is visible · final page'
  );
  assert.equal(presentation.entryText('/lists'), 'opens /lists before the first step');
  // No stage on the step's replies: final is absent, and the reading marks no final page.
  assert.equal(
    presentation.observationText({
      observable: 'count',
      target: 'items',
      value: '3',
      immediate: false,
    }),
    'items shows 3'
  );
  assert.equal(
    presentation.gestureText({ action: 'navigate', target: '/lists', value: '' }),
    'navigate to /lists'
  );
});

test('a browser step shows no outcome: it states none', () => {
  const s = scenarioWith({
    entry: '/lists',
    browser: 'member',
    setup: [],
    env: [],
    steps: [
      {
        seq: 2,
        operation: 'AddItem',
        principal: 'member',
        inputs: [],
        probes: [],
        ui: { actions: [{ action: 'click', target: 'add', value: '' }], observations: [] },
      },
    ],
  });
  const row = presentation.presentScenario(s, 'listAccess', noModels).stimuli[0];
  assert.equal(row.expect.kind, 'none');
  assert.deepEqual(row.missing, []);
  assert.equal(row.ui.actions.length, 1);
});

test('a step whose operation does not resolve still owes its operation and outcome', () => {
  const s = scenarioWith({
    entry: '',
    browser: '',
    setup: [],
    env: [],
    steps: [{ seq: 2, operation: '', principal: '', inputs: [], probes: [] }],
  });
  s.stimuli[0].input.op = '';
  const row = presentation.presentScenario(s, 'listAccess', noModels).stimuli[0];
  assert.equal(row.expect.kind, 'missing');
  assert.deepEqual(row.missing, ['operation', 'expected result or error']);
});
