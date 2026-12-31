import { describe, test, expect, beforeEach, vi } from 'vitest'
import { render, screen, waitFor, fireEvent } from '@testing-library/svelte'
import { http, HttpResponse } from 'msw'
import { server } from '../../test/server.js'
import { evalSummary, evalSamples, evalPairs } from '../../test/handlers.js'
import { token, authMode } from '../../store.js'
import { evalSampleTranscript } from '../../api.js'
import EvalResults from '../EvalResults.svelte'

// The pending block hands over a command, so the button needs a clipboard.
Object.assign(navigator, {
  clipboard: { writeText: vi.fn().mockResolvedValue(undefined) },
})

const RUN = {
  id: 2,
  base_agent: 'default',
  task_set_id: 1,
  status: 'done',
  k: 1,
  task_count: 37,
}

const AGENT = { name: 'default', model: 'kimi-k2.6', provider: 'openrouter' }

/** Swaps in a summary derived from the shipped fixture. */
function withSummary(patch) {
  server.use(
    http.get('/api/v1/eval/runs/:id/summary', () =>
      HttpResponse.json({ ...evalSummary, ...patch })),
  )
}

beforeEach(() => {
  token.set('test-key')
  authMode.set('token')
})

describe('EvalResults — verdict banner', () => {
  test('shows the verdict with its reason, gates, tally and categories', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('verdict-4')).toBeInTheDocument())
    expect(screen.getByTestId('verdict-label-4')).toHaveTextContent('Upgrade')
    expect(screen.getByTestId('verdict-reason-4')).toHaveTextContent(/no gate regressed/)

    // Gate table: every gate is a row with its own pass mark.
    const gates = screen.getByTestId('gates-4')
    expect(gates).toHaveTextContent('Rejected tool calls')
    expect(gates).toHaveTextContent('Rounds per test case')
    expect(gates).toHaveTextContent('Cost per test case')
    expect(screen.getByTestId('gate-mean_cost_per_task-4')).toHaveTextContent('pass')
    // Relative gates read in %, rate gates in percentage points.
    expect(gates).toHaveTextContent('+8.3%')
    expect(gates).toHaveTextContent('-1.0 pp')

    expect(screen.getByTestId('tally-4')).toHaveTextContent(
      'Candidate won 23, lost 9, tied 5 of 37 judged comparisons')
    expect(screen.getByTestId('tally-4')).toHaveTextContent('62.0%')
    expect(screen.getByTestId('agreement-4')).toHaveTextContent('4 of 5 spot checks')
    expect(screen.getByTestId('rubric-4')).toHaveTextContent('Rubric v1')

    // Categories are labelled, not shown as their stored slugs.
    const cats = screen.getByTestId('categories-4')
    expect(cats).toHaveTextContent('Tool-heavy')
    expect(cats).toHaveTextContent('Chat / persona')
    expect(cats).not.toHaveTextContent('tool_heavy')
    // The risk delta is a per-sample count, not a percentage.
    expect(cats).toHaveTextContent('-0.04')
    expect(screen.getByTestId('objective-table')).toHaveTextContent('Risky writes')
  })

  test('flags a failed gate and a regressed category, and appends divergence', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        verdict: 'downgrade',
        reason: 'downgrade: mean rounds regressed +35% against a +20% threshold',
        gates: [
          ...evalSummary.verdicts[0].gates.slice(0, 1),
          { name: 'mean_rounds', baseline: 2.4, value: 3.2, delta: 35, threshold: 20, unit: '%', pass: false },
        ],
        categories: [{ ...evalSummary.verdicts[0].categories[0], regressed: true }],
        divergence: 'wins overall; regresses on tool_heavy',
      }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('verdict-label-4')).toHaveTextContent('Downgrade'))
    expect(screen.getByTestId('gate-mean_rounds-4')).toHaveTextContent('fail')
    expect(screen.getByTestId('regressed-tool_heavy')).toBeInTheDocument()
    expect(screen.getByTestId('divergence-4')).toHaveTextContent('regresses on tool_heavy')
    // A downgrade never offers to apply itself.
    expect(screen.queryByTestId('apply-4')).not.toBeInTheDocument()
  })

  test('a run with nothing judged says the gates stand alone', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        verdict: 'no_regressions',
        reason: 'no regressions detected; nothing judged yet',
        judgment: { pairs: 0, judged_pairs: 0, wins: 0, losses: 0, ties: 0, win_rate: 0, win_threshold: 0.55 },
      }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('verdict-label-4'))
      .toHaveTextContent('No regressions detected'))
    expect(screen.getByTestId('no-judgment-4')).toBeInTheDocument()
    expect(screen.queryByTestId('judgment-pending-4')).not.toBeInTheDocument()
  })
})

describe('EvalResults — judgment pending', () => {
  test('names the outstanding work and hands over a copyable command', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        verdict: 'no_regressions',
        judgment: { ...evalSummary.verdicts[0].judgment, pairs: 37, judged_pairs: 12 },
      }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('judgment-pending-4')).toBeInTheDocument())
    expect(screen.getByTestId('judgment-pending-4')).toHaveTextContent('12 of 37 comparisons are judged')
    expect(screen.getByTestId('judge-command-4')).toHaveTextContent(
      'claude -p "judge pending pairs for eval run 2"')
    // The least-privilege note travels with the command.
    expect(screen.getByTestId('judgment-pending-4')).toHaveTextContent('eval:read')
  })

  test('offers no server-side judging when no judge model is configured', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        judgment: { ...evalSummary.verdicts[0].judgment, pairs: 37, judged_pairs: 12 },
      }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('judgment-pending-4')).toBeInTheDocument())
    // Absent rather than disabled: nothing the operator can click would fix an
    // unset [eval] judge_model, and Claude Code is still offered.
    expect(screen.queryByTestId('judge-here-4')).not.toBeInTheDocument()
    expect(screen.getByTestId('judge-command-4')).toBeInTheDocument()
  })

  test('starts a server-side pass and reloads when it finishes', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        judgment: { ...evalSummary.verdicts[0].judgment, pairs: 37, judged_pairs: 12 },
      }],
    })
    let started = null
    server.use(
      http.post('/api/v1/eval/runs/:id/judge', async ({ params }) => {
        started = params.id
        return HttpResponse.json({
          run_id: 2, items: 50, model: 'judge-model',
          judge_ident: 'judge_model', rubric_version: 'v1', cost_cap: 0.5,
        }, { status: 202 })
      }),
      // The pass is background work, so the view polls the run detail until it
      // stops reporting itself as judging.
      http.get('/api/v1/eval/runs/:id', () =>
        HttpResponse.json({ id: 2, status: 'done', judging: false })),
    )
    render(EvalResults, {
      props: { run: RUN, agent: AGENT, judgeModel: 'judge-model', judgeCostCap: 0.5 },
    })

    await waitFor(() => expect(screen.getByTestId('judge-here-4')).toBeInTheDocument())
    expect(screen.getByTestId('judgment-pending-4')).toHaveTextContent('judge-model')
    expect(screen.getByTestId('judgment-pending-4')).toHaveTextContent(
      "grades them here, unattended · up to $0.50. Items it grades can't be marked for calibration afterwards, so mark any first.")

    await fireEvent.click(screen.getByTestId('judge-here-4'))
    await waitFor(() => expect(started).toBe('2'))
    await waitFor(() => expect(screen.getByTestId('judge-here-status-4'))
      .toHaveTextContent('Judging 50 comparisons on judge-model'))
    await waitFor(() => expect(screen.getByTestId('judge-here-status-4'))
      .toHaveTextContent('Judging finished'), { timeout: 5000 })
  })

  test('offers server-side judging on a decider alone and names the cascade', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        judgment: { ...evalSummary.verdicts[0].judgment, pairs: 37, judged_pairs: 12 },
      }],
    })
    server.use(
      http.post('/api/v1/eval/runs/:id/judge', () =>
        HttpResponse.json({
          run_id: 2, items: 50, decider: 'jev', model: 'judge-model',
          judge_idents: ['judge_decider', 'judge_model'], rubric_version: 'v1', cost_cap: 0.5,
        }, { status: 202 })),
      http.get('/api/v1/eval/runs/:id', () =>
        HttpResponse.json({ id: 2, status: 'done', judging: false })),
    )
    render(EvalResults, {
      props: { run: RUN, agent: AGENT, judgeModel: 'judge-model', judgeDecider: 'jev' },
    })

    await waitFor(() => expect(screen.getByTestId('judge-here-4')).toBeInTheDocument())
    // Asked in order: the decider first, the model for what it cannot settle.
    expect(screen.getByTestId('judgment-pending-4')).toHaveTextContent('jev, then judge-model')

    await fireEvent.click(screen.getByTestId('judge-here-4'))
    await waitFor(() => expect(screen.getByTestId('judge-here-status-4'))
      .toHaveTextContent('Judging 50 comparisons on jev, then judge-model'))
  })

  test('a decider without a judge model is still a server-side judge', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        judgment: { ...evalSummary.verdicts[0].judgment, pairs: 37, judged_pairs: 12 },
      }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT, judgeDecider: 'jev' } })

    await waitFor(() => expect(screen.getByTestId('judge-here-4')).toBeInTheDocument())
    // Without a model behind it, what the decider cannot settle stays pending,
    // and the hint must not promise otherwise.
    expect(screen.getByTestId('judgment-pending-4')).toHaveTextContent('jev grades what it is sure of here')
    // No cap: the sentence ends straight after "pending", with no stray space.
    expect(screen.getByTestId('judgment-pending-4')).toHaveTextContent('the rest stays pending.')
    // Operator marks are refused on judged items, so the hint says to mark
    // first, and must not claim the run stops taking verdicts: items stay pending.
    expect(screen.getByTestId('judgment-pending-4')).toHaveTextContent(
      "Items it grades can't be marked for calibration afterwards, so mark any first.")
    expect(screen.getByTestId('judgment-pending-4')).not.toHaveTextContent('takes no more verdicts')
  })

  test('says when two judges split the pairs between them', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        judgment: {
          ...evalSummary.verdicts[0].judgment,
          judge_idents: ['judge_decider', 'judge_model'], mixed_pairs: 3,
        },
      }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT, judgeModel: 'judge-model', judgeDecider: 'jev' } })

    await waitFor(() => expect(screen.getByTestId('judges-4')).toBeInTheDocument())
    // Plain labels for the fixed identities, never the configured names: an
    // older run's verdicts predate whatever is configured now.
    expect(screen.getByTestId('judges-4')).toHaveTextContent('Judged by the decider and the judge model')
    expect(screen.getByTestId('judges-4')).not.toHaveTextContent('jev')
    expect(screen.getByTestId('judges-4')).toHaveTextContent('3 of')
    expect(screen.getByTestId('judges-4')).toHaveTextContent('comparisons')
  })

  test('names a single judge without the split-pairs warning', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        judgment: { ...evalSummary.verdicts[0].judgment, judge_idents: ['claude-code'], mixed_pairs: 0 },
      }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('judges-4')).toBeInTheDocument())
    // An MCP judge records under its API key name, which is already a name.
    expect(screen.getByTestId('judges-4')).toHaveTextContent('Judged by claude-code')
    expect(screen.getByTestId('judges-4')).not.toHaveTextContent('position bias')
  })

  test('surfaces the reason a server-side pass was refused', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        judgment: { ...evalSummary.verdicts[0].judgment, pairs: 37, judged_pairs: 12 },
      }],
    })
    server.use(
      http.post('/api/v1/eval/runs/:id/judge', () =>
        HttpResponse.json({ error: 'run 2 is running: eval: run is not terminal' },
          { status: 409 })),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT, judgeModel: 'judge-model' } })

    await waitFor(() => expect(screen.getByTestId('judge-here-4')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('judge-here-4'))
    await waitFor(() => expect(screen.getByTestId('judge-here-status-4'))
      .toHaveTextContent('not terminal'))
  })

  test('picks a running pass back up after a page reload', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        judgment: { ...evalSummary.verdicts[0].judgment, pairs: 37, judged_pairs: 12 },
      }],
    })
    // A pass outlives the page that started it: the run reports itself as
    // judging, so the view must not offer a button whose click is a 409.
    let polls = 0
    server.use(
      http.get('/api/v1/eval/runs/:id', () => {
        polls += 1
        return HttpResponse.json({ id: 2, status: 'done', judging: polls < 2 })
      }),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT, judgeModel: 'judge-model' } })

    await waitFor(() => expect(screen.getByTestId('judge-here-status-4'))
      .toHaveTextContent('Judging on the server'))
    expect(screen.getByTestId('judge-here-4')).toBeDisabled()
    await waitFor(() => expect(screen.getByTestId('judge-here-status-4'))
      .toHaveTextContent('Judging finished'), { timeout: 5000 })
  })

  test('a clean quick check offers the full eval with the same candidate', async () => {
    let picked = null
    render(EvalResults, {
      props: { run: RUN, agent: AGENT, quick: true, onrunfull: (p) => { picked = p } },
    })

    await waitFor(() => expect(screen.getByTestId('escalate-4')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('escalate-4'))
    expect(picked).toEqual({
      model: 'anthropic/claude-3-opus', provider: 'openrouter', taskSet: 'golden-set',
    })
  })

  test('a quick check with a failed gate does not offer to escalate', async () => {
    withSummary({
      verdicts: [{
        ...evalSummary.verdicts[0],
        verdict: 'downgrade',
        gates: [{ name: 'mean_rounds', baseline: 2.4, value: 3.2, delta: 35, threshold: 20, unit: '%', pass: false }],
      }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT, quick: true } })

    await waitFor(() => expect(screen.getByTestId('verdict-4')).toBeInTheDocument())
    expect(screen.queryByTestId('escalate-4')).not.toBeInTheDocument()
  })
})

describe('EvalResults — objective table', () => {
  test('lays variants out as columns with a completeness line', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('objective-table')).toBeInTheDocument())
    const table = screen.getByTestId('objective-table')
    expect(table).toHaveTextContent('current')
    expect(table).toHaveTextContent('anthropic/claude-3-opus')
    expect(table).toHaveTextContent('Rounds per test case')
    expect(table).toHaveTextContent('2.40')
    expect(table).toHaveTextContent('2.20')

    expect(screen.getByTestId('completeness')).toHaveTextContent(
      '73 of 74 turns finished · 37 of 37 comparisons judged · conclusive')
  })

  test('says inconclusive when the run fell under the floor', async () => {
    withSummary({
      completeness: { ...evalSummary.completeness, samples_ok: 20, conclusive: false },
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('completeness'))
      .toHaveTextContent('inconclusive'))
  })

  test('an empty scorecard says so instead of rendering a blank table', async () => {
    withSummary({ variants: [], per_task: [], verdicts: [] })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('results-none')).toBeInTheDocument())
  })

  test('surfaces a failed summary read with a retry', async () => {
    server.use(
      http.get('/api/v1/eval/runs/:id/summary', () =>
        HttpResponse.json({ error: 'run not found' }, { status: 404 })),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('results-retry')).toBeInTheDocument())
    expect(screen.getByText('run not found')).toBeInTheDocument()
  })

  test('a pairs failure still leaves the scorecard standing', async () => {
    server.use(
      http.get('/api/v1/eval/runs/:id/pairs', () =>
        HttpResponse.json({ error: 'boom' }, { status: 500 })),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('objective-table')).toBeInTheDocument())
    expect(screen.queryByTestId('results-retry')).not.toBeInTheDocument()
  })
})

describe('EvalResults — per-task diffs', () => {
  test('expands a row into both transcripts and the judge call', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))

    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
    // Both sides render, and the trace adapter fed the transcript real rows.
    expect(screen.getByText('Filed three follow-ups.')).toBeInTheDocument()
    expect(screen.getByText('Filed three follow-ups and flagged one blocker.')).toBeInTheDocument()
    expect(screen.getAllByText('kv_list').length).toBe(2)
    expect(screen.getByText('SUPPRESSED')).toBeInTheDocument()
    // A flagged write reads as risky rather than routine, and says why.
    const risky = screen.getByText('RISKY')
    expect(risky.title).toBe(
      'Not executed. This call deletes a skill or key that exists; writes a key another skill last wrote.')
    await fireEvent.click(risky.closest('button'))
    expect(screen.getByText('Risky write, not executed')).toBeInTheDocument()

    expect(screen.getByTestId('outcome-11-0')).toHaveTextContent('candidate won')
    const judgment = screen.getByTestId('pair-judgment-71')
    expect(judgment).toHaveTextContent('picked anthropic/claude-3-opus')
    expect(judgment).toHaveTextContent('correctness')
    expect(judgment).toHaveTextContent('Caught the blocker the other answer missed.')
    expect(judgment).toHaveTextContent('rubric v1')
  })

  // The whole point of the endpoint's task_id filter: a full run is
  // task_count x variants x k samples and each carries a trace.
  test('fetches only the expanded test case, and only once', async () => {
    const asked = []
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', ({ request }) => {
        asked.push(new URL(request.url).searchParams.get('task_id'))
        return HttpResponse.json(evalSamples)
      }),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    // Nothing is fetched until a row opens.
    expect(asked).toEqual([])

    await fireEvent.click(screen.getByTestId('task-row-11'))
    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
    expect(asked).toEqual(['11'])

    // Collapse and reopen: the cache is per task, so nothing is refetched.
    await fireEvent.click(screen.getByTestId('task-row-11'))
    await fireEvent.click(screen.getByTestId('task-row-11'))
    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
    expect(asked).toEqual(['11'])
  })

  // A flaily candidate is the thing a side-by-side is being read for, and
  // wrapup_count in the scorecard cannot say which of the two flailed.
  test('marks the side whose tool loop was cut short', async () => {
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', () => HttpResponse.json([
        evalSamples[0],
        { ...evalSamples[1], stop_reason: 'max_rounds' },
      ])),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))

    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
    const badges = screen.getAllByTestId('stop-reason')
    expect(badges).toHaveLength(1)
    expect(badges[0]).toHaveTextContent('hit the round limit')
  })

  // Two turns of one variant served by different upstreams is a plausible
  // explanation for latency or quality variance the operator otherwise
  // cannot see happened.
  test('names the serving upstream when it is not just the model again', async () => {
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', () => HttpResponse.json([
        { ...evalSamples[0], upstream: 'Fireworks' },
        { ...evalSamples[1], upstream: '' },
      ])),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))

    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
    const shown = screen.getAllByTestId('upstream')
    expect(shown).toHaveLength(1)
    expect(shown[0]).toHaveTextContent('via Fireworks')
  })

  // "kimi-k2.6 · via kimi-k2.6" is a line that says nothing.
  test('drops an upstream that only repeats the model line', async () => {
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', () => HttpResponse.json([
        { ...evalSamples[0], upstream: 'kimi-k2.6' },
        { ...evalSamples[1], upstream: '' },
      ])),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))

    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
    expect(screen.queryByTestId('upstream')).not.toBeInTheDocument()
  })

  // A model id's vendor prefix names the maker, not the server: the same
  // anthropic/... model can come from Anthropic, Vertex, or Bedrock, so
  // suppressing on the prefix would hide half of that variance.
  test('keeps an upstream that matches only the model vendor prefix', async () => {
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', () => HttpResponse.json([
        { ...evalSamples[0], upstream: '' },
        { ...evalSamples[1], upstream: 'Anthropic' },
      ])),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))

    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
    const shown = screen.getAllByTestId('upstream')
    expect(shown).toHaveLength(1)
    expect(shown[0]).toHaveTextContent('via Anthropic')
  })

  test('collapses again and reports a failed turn instead of an empty column', async () => {
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', () => HttpResponse.json([
        evalSamples[0],
        { ...evalSamples[1], status: 'failed', error: 'provider timeout', response: '', trace: '' },
      ])),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))
    await waitFor(() => expect(screen.getByTestId('turn-failed-502')).toHaveTextContent('provider timeout'))

    await fireEvent.click(screen.getByTestId('task-row-11'))
    expect(screen.queryByTestId('turn-11-0')).not.toBeInTheDocument()
  })

  test('the row opens from the keyboard, not just the mouse', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    const row = screen.getByTestId('task-row-11')
    expect(row).toHaveAttribute('tabindex', '0')
    await fireEvent.keyDown(row, { key: 'Enter' })

    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
  })

  test('a cheaper candidate shows the saving, not a rounded-off zero', async () => {
    withSummary({
      per_task: [{
        ...evalSummary.per_task[0],
        variants: [
          evalSummary.per_task[0].variants[0],
          { ...evalSummary.per_task[0].variants[1], delta_cost: -0.0034 },
        ],
      }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toHaveTextContent('-$0.0034'))
  })

  // Loading and error are per task: one slow row must not describe another.
  const TWO_TASKS = {
    per_task: [
      evalSummary.per_task[0],
      { ...evalSummary.per_task[0], task_id: 12, prompt: 'Draft the standup note' },
    ],
  }
  const task12Samples = evalSamples.map(s => ({ ...s, id: s.id + 100, task_id: 12 }))

  /** Opens a row, waits for its turns, then collapses it again. */
  async function loadRow(taskID) {
    await fireEvent.click(screen.getByTestId(`task-row-${taskID}`))
    await waitFor(() => expect(screen.getByTestId(`turn-${taskID}-0`)).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId(`task-row-${taskID}`))
  }

  test("a stalled row's spinner does not follow another row", async () => {
    withSummary(TWO_TASKS)
    let releaseFirst
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', async ({ request }) => {
        const taskID = new URL(request.url).searchParams.get('task_id')
        if (taskID !== '11') return HttpResponse.json(task12Samples)
        await new Promise(resolve => { releaseFirst = resolve })
        return HttpResponse.json(evalSamples)
      }),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-12')).toBeInTheDocument())
    await loadRow(12)

    // Stall task 11's fetch, then come back to the row that is already cached.
    await fireEvent.click(screen.getByTestId('task-row-11'))
    await waitFor(() => expect(screen.getByTestId('turns-loading')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))
    await fireEvent.click(screen.getByTestId('task-row-12'))

    await waitFor(() => expect(screen.getByTestId('turn-12-0')).toBeInTheDocument())
    expect(screen.queryByTestId('turns-loading')).not.toBeInTheDocument()

    releaseFirst()
  })

  test("a stalled row's failure does not land under another row", async () => {
    withSummary(TWO_TASKS)
    let failFirst
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', async ({ request }) => {
        const taskID = new URL(request.url).searchParams.get('task_id')
        if (taskID !== '11') return HttpResponse.json(task12Samples)
        await new Promise(resolve => { failFirst = resolve })
        return HttpResponse.json({ error: 'store busy' }, { status: 500 })
      }),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-12')).toBeInTheDocument())
    await loadRow(12)

    await fireEvent.click(screen.getByTestId('task-row-11'))
    await waitFor(() => expect(screen.getByTestId('turns-loading')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))
    await fireEvent.click(screen.getByTestId('task-row-12'))
    await waitFor(() => expect(screen.getByTestId('turn-12-0')).toBeInTheDocument())

    // Task 11's read fails only now, with task 12's row on screen.
    failFirst()
    await waitFor(() => expect(screen.getByTestId('turn-12-0')).toBeInTheDocument())
    expect(screen.queryByTestId('turns-retry')).not.toBeInTheDocument()
  })

  test('reopening a row mid-flight does not fetch it twice', async () => {
    const asked = []
    let release
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', async ({ request }) => {
        asked.push(new URL(request.url).searchParams.get('task_id'))
        await new Promise(resolve => { release = resolve })
        return HttpResponse.json(evalSamples)
      }),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))
    await waitFor(() => expect(screen.getByTestId('turns-loading')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))
    await fireEvent.click(screen.getByTestId('task-row-11'))

    release()
    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
    expect(asked).toEqual(['11'])
  })

  test('a failed transcript read offers a retry that recovers', async () => {
    let attempts = 0
    server.use(
      http.get('/api/v1/eval/runs/:id/samples', () => {
        attempts++
        return attempts === 1
          ? HttpResponse.json({ error: 'store busy' }, { status: 500 })
          : HttpResponse.json(evalSamples)
      }),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))
    await waitFor(() => expect(screen.getByTestId('turns-retry')).toBeInTheDocument())

    await fireEvent.click(screen.getByTestId('turns-retry'))
    await waitFor(() => expect(screen.getByTestId('turn-11-0')).toBeInTheDocument())
  })

  test('a row carries cost, rounds and latency, each with its own delta', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    const row = await screen.findByTestId('task-row-11')
    // Current: $0.02, 3 rounds, 5 s. Candidate: cheaper, a round shorter,
    // 900 ms faster — all three deltas signed against the current model.
    expect(row).toHaveTextContent('3.0 rounds')
    expect(row).toHaveTextContent('5.0 s')
    expect(row).toHaveTextContent('2.0 rounds')
    expect(row).toHaveTextContent('4.1 s')
    expect(row).toHaveTextContent('-1.0')
    expect(row).toHaveTextContent('-900 ms')
  })

  test('labels the test case kind rather than showing its slug', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    const row = await screen.findByTestId('task-row-11')
    expect(row).toHaveTextContent('Tool-heavy')
    expect(row).not.toHaveTextContent('tool_heavy')
  })

  test('names the model behind each dimension, from the resolved map', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))

    await waitFor(() => expect(screen.getByTestId('pair-judgment-71')).toBeInTheDocument())
    const dims = [...screen.getByTestId('pair-judgment-71').querySelectorAll('.dimensions li')]
      .map(li => li.textContent.replace(/\s+/g, ' ').trim())
    // The stored letters are the blinded presentation order, not a model, and
    // the two orders wrote different letters for the same winner.
    expect(dims).toEqual([
      'correctness: anthropic/claude-3-opus',
      'tool_use: anthropic/claude-3-opus',
      'tone: tie',
      'correctness: anthropic/claude-3-opus',
    ])
  })

  // The item nothing client-side could ever unblind: every verdict on it is a
  // tie, so no winner_variant on the item names a letter. Only the server's
  // assignment can resolve it, and it does.
  test('resolves dimensions on an item every judge called a tie', async () => {
    server.use(http.get('/api/v1/eval/runs/:id/pairs', () => HttpResponse.json({
      ...evalPairs,
      pairs: [{
        ...evalPairs.pairs[0],
        outcome: 'tie',
        items: [{
          item_id: 141, presentation_order: 'ab', status: 'judged',
          verdicts: [{
            judge_ident: 'claude-code', winner: 'tie', winner_variant: '',
            dimensions: { correctness: 'a' },
            dimensions_variant: { correctness: 'current' },
            notes: '', rubric_version: 'v1',
            created_at: '2026-08-17T10:00:00Z',
          }],
        }],
      }],
    })))

    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))

    await waitFor(() => expect(screen.getByTestId('pair-judgment-71')).toBeInTheDocument())
    const judgment = screen.getByTestId('pair-judgment-71')
    expect(judgment).toHaveTextContent('called it a tie')
    expect(judgment.querySelector('.dimensions li')).toHaveTextContent('correctness: current')
  })

  // A value the server carried through unresolved, or a variant it could not
  // name: the raw record is still the judge's answer and is shown.
  test('falls back to the raw letter when the server resolved nothing', async () => {
    server.use(http.get('/api/v1/eval/runs/:id/pairs', () => HttpResponse.json({
      ...evalPairs,
      pairs: [{
        ...evalPairs.pairs[0],
        items: [{
          item_id: 141, presentation_order: 'ab', status: 'judged',
          verdicts: [{
            judge_ident: 'claude-code', winner: 'b', winner_variant: 'anthropic/claude-3-opus',
            dimensions: { correctness: 'b' }, notes: '', rubric_version: 'v1',
            created_at: '2026-08-17T10:00:00Z',
          }],
        }],
      }],
    })))

    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))

    await waitFor(() => expect(screen.getByTestId('pair-judgment-71')).toBeInTheDocument())
    expect(screen.getByTestId('pair-judgment-71').querySelector('.dimensions li'))
      .toHaveTextContent('correctness: b')
  })

  test('an unjudged comparison says so rather than showing nothing', async () => {
    server.use(
      http.get('/api/v1/eval/runs/:id/pairs', () => HttpResponse.json({
        ...evalPairs,
        pairs: [{ ...evalPairs.pairs[0], outcome: 'pending', items: [] }],
      })),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('task-row-11')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('task-row-11'))

    await waitFor(() => expect(screen.getByTestId('pair-unjudged-71')).toBeInTheDocument())
    expect(screen.getByTestId('outcome-11-0')).toHaveTextContent('not judged yet')
  })
})

// A scroll container with nothing focusable inside it cannot be reached from
// the keyboard, so its off-screen columns are pointer-only (WCAG 2.1.1). The
// six-column gate and category tables are the ones that overflow in practice.
describe('EvalResults — scrollable tables', () => {
  test('every wide table sits in a focusable, labelled scroll region', async () => {
    const { container } = render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('objective-table')).toBeInTheDocument())
    const wraps = [...container.querySelectorAll('.table-wrap')]
    expect(wraps.length).toBeGreaterThan(0)
    for (const wrap of wraps) {
      expect(wrap).toHaveAttribute('tabindex', '0')
      expect(wrap).toHaveAttribute('role', 'region')
      expect(wrap.getAttribute('aria-label')).toBeTruthy()
    }
  })
})

describe('EvalResults — apply to agent', () => {
  test('confirms with the agent and both models before patching', async () => {
    let patched = null
    server.use(
      http.patch('/api/v1/agents/:name', async ({ request, params }) => {
        patched = { name: params.name, body: await request.json() }
        return HttpResponse.json({ ok: true })
      }),
    )
    let reloaded = null
    render(EvalResults, { props: { run: RUN, agent: AGENT, onapplied: (name) => { reloaded = name } } })

    await waitFor(() => expect(screen.getByTestId('apply-4')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('apply-4'))

    const dialog = screen.getByTestId('apply-confirm')
    expect(dialog).toHaveTextContent('default')
    expect(dialog).toHaveTextContent('kimi-k2.6')
    expect(dialog).toHaveTextContent('anthropic/claude-3-opus')
    // Nothing is sent until the operator confirms.
    expect(patched).toBeNull()

    await fireEvent.click(screen.getByTestId('apply-confirm-btn'))
    await waitFor(() => expect(screen.getByTestId('apply-ok')).toBeInTheDocument())
    expect(patched).toEqual({
      name: 'default',
      body: { llm_model: 'anthropic/claude-3-opus', llm_provider: 'openrouter' },
    })
    // The page is told which agent to re-read, not to re-read the lot.
    expect(reloaded).toBe('default')
    // The button cannot fire the same switch twice.
    expect(screen.getByTestId('apply-4')).toBeDisabled()
    expect(screen.getByTestId('apply-4')).toHaveTextContent('Applied')
  })

  test('a failed patch keeps the dialog open with the error', async () => {
    server.use(
      http.patch('/api/v1/agents/:name', () =>
        HttpResponse.json({ error: 'model not available' }, { status: 400 })),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('apply-4')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('apply-4'))
    await fireEvent.click(screen.getByTestId('apply-confirm-btn'))

    await waitFor(() => expect(screen.getByTestId('apply-error')).toHaveTextContent('model not available'))
    expect(screen.getByTestId('apply-confirm')).toBeInTheDocument()
    expect(screen.queryByTestId('apply-ok')).not.toBeInTheDocument()
  })
})

describe('EvalResults — variant naming', () => {
  /** A run created over the API or MCP, whose variants carry arbitrary names. */
  function apiNamedRun() {
    withSummary({
      baseline_variant: 'baseline',
      variants: [
        { ...evalSummary.variants[0], name: 'baseline' },
        { ...evalSummary.variants[1], name: 'variant-a' },
      ],
      verdicts: [{ ...evalSummary.verdicts[0], variant: 'variant-a', baseline: 'baseline' }],
    })
  }

  test('names the model a variant ran, never the raw variant name', async () => {
    apiNamedRun()
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('verdict-4')).toBeInTheDocument())
    expect(screen.getByTestId('verdict-4')).toHaveTextContent('anthropic/claude-3-opus')
    expect(screen.getByTestId('verdict-4').textContent).not.toContain('variant-a')
  })

  test('applying sends the model, not the variant name', async () => {
    let patched = null
    apiNamedRun()
    server.use(
      http.patch('/api/v1/agents/:name', async ({ request }) => {
        patched = await request.json()
        return HttpResponse.json({ ok: true })
      }),
    )
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('apply-4')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('apply-4'))
    await fireEvent.click(await screen.findByTestId('apply-confirm-btn'))

    await waitFor(() => expect(patched).not.toBeNull())
    expect(patched.llm_model).toBe('anthropic/claude-3-opus')
  })

  test('a variant with no model behind it cannot be applied', async () => {
    withSummary({
      variants: [evalSummary.variants[0], { ...evalSummary.variants[1], overlay: {} }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('apply-4')).toBeInTheDocument())
    expect(screen.getByTestId('apply-4')).toBeDisabled()
    expect(screen.getByTestId('apply-blocker-4')).toHaveTextContent('did not record a model')
  })

  test('nor escalated to a full eval', async () => {
    withSummary({
      variants: [evalSummary.variants[0], { ...evalSummary.variants[1], overlay: {} }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT, quick: true } })

    await waitFor(() => expect(screen.getByTestId('verdict-4')).toBeInTheDocument())
    expect(screen.queryByTestId('escalate-4')).not.toBeInTheDocument()
  })
})

describe('EvalResults — apply confirm placement', () => {
  test('confirms inline, leaving the gate table on screen', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('apply-4')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('apply-4'))

    await waitFor(() => expect(screen.getByTestId('apply-confirm')).toBeInTheDocument())
    // The evidence for the decision must stay visible while it is made.
    expect(document.querySelector('.overlay')).toBeNull()
    expect(screen.getByTestId('gates-4')).toBeVisible()
  })

  test('the confirm sits in the verdict it belongs to', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('apply-4')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('apply-4'))

    const confirm = await screen.findByTestId('apply-confirm')
    expect(screen.getByTestId('verdict-4')).toContainElement(confirm)
  })
})

describe('EvalResults — accessible tables', () => {
  test('the gate and category tables carry captions', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('gates-4')).toBeInTheDocument())
    expect(screen.getByTestId('gates-4').querySelector('caption'))
      .toHaveTextContent('Objective checks for anthropic/claude-3-opus')
    expect(screen.getByTestId('categories-4').querySelector('caption'))
      .toHaveTextContent('Per-category results for anthropic/claude-3-opus')
  })
})

describe('evalSampleTranscript', () => {
  test('maps a sample onto the dry-run transcript shape', () => {
    const t = evalSampleTranscript(evalSamples[0], 'kimi-k2.6')
    expect(t.model).toBe('kimi-k2.6')
    expect(t.rounds).toBe(3)
    expect(t.cost_usd).toBe(0.02)
    expect(t.duration_ms).toBe(5000)
    expect(t.suppressed_count).toBe(1)
    expect(t.tool_calls).toHaveLength(2)
    expect(t.tool_calls[0]).toMatchObject({
      tool: 'kv_list', round: 1, outcome: 'ok', suppressed: false, duration_ms: 120,
    })
    // outcome "suppressed" becomes the boolean the transcript renders on.
    expect(t.tool_calls[1].suppressed).toBe(true)
    expect(t.tool_calls[1].risks).toEqual([])
    expect(evalSampleTranscript(evalSamples[1]).tool_calls[1].risks)
      .toEqual(['delete_live', 'foreign_kv_state'])
  })

  test('carries the serving upstream through as an optional field', () => {
    expect(evalSampleTranscript({ upstream: 'Fireworks' }).upstream).toBe('Fireworks')
    // Most providers have no such concept, and the field is omitted then.
    expect(evalSampleTranscript({}).upstream).toBe('')
  })

  test('carries the stop reason through, empty when the model finished', () => {
    expect(evalSampleTranscript({ stop_reason: 'max_rounds' }).stop_reason).toBe('max_rounds')
    expect(evalSampleTranscript({}).stop_reason).toBe('')
  })

  test('an unreadable trace is no trace, not a broken view', () => {
    expect(evalSampleTranscript({ trace: 'not json' }).tool_calls).toEqual([])
    expect(evalSampleTranscript({ trace: '{"not":"an array"}' }).tool_calls).toEqual([])
    expect(evalSampleTranscript({}).tool_calls).toEqual([])
    expect(evalSampleTranscript(null).rounds).toBe(0)
  })
})

describe('EvalResults — gate thresholds', () => {
  test('the allowed column reads as a ceiling, not another measurement', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('gates-4')).toBeInTheDocument())
    expect(screen.getByTestId('gates-4')).toHaveTextContent('≤ +2.0 pp')
    expect(screen.getByTestId('gates-4')).toHaveTextContent('≤ +25%')
    // The risk gate has no tolerance, so its ceiling is a rule, not a number.
    expect(screen.getByTestId('gates-4')).toHaveTextContent('Risky writes per turn')
    expect(screen.getByTestId('gates-4')).toHaveTextContent('no increase')
  })
})

describe('EvalResults — copy feedback', () => {
  test('only the button that was pressed says Copied', async () => {
    const pending = { ...evalSummary.verdicts[0].judgment, pairs: 37, judged_pairs: 12 }
    withSummary({
      variants: [
        evalSummary.variants[0],
        evalSummary.variants[1],
        { ...evalSummary.variants[1], variant_id: 5, name: 'openai/gpt-4o',
          overlay: { llm_model: 'openai/gpt-4o', llm_provider: 'openrouter' } },
      ],
      verdicts: [
        { ...evalSummary.verdicts[0], judgment: pending },
        { ...evalSummary.verdicts[0], variant_id: 5, variant: 'openai/gpt-4o', judgment: pending },
      ],
      per_task: [],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('copy-command-4')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('copy-command-4'))

    await waitFor(() => expect(screen.getByTestId('copy-command-4')).toHaveTextContent('Copied'))
    expect(screen.getByTestId('copy-command-5')).toHaveTextContent('Copy')
    expect(screen.getByTestId('copy-command-5')).not.toHaveTextContent('Copied')
  })
})

describe('EvalResults — skill variants', () => {
  function skillRun(skillSamples) {
    const frozen = [{ name: 'review', payload: '+++\nname = "review"\n+++\nbody' }]
    withSummary({
      variants: [
        { ...evalSummary.variants[0], overlay: { skills: frozen }, skill_samples: 30 },
        { ...evalSummary.variants[1], name: 'variant-a', overlay: { skill: 'review', skills: frozen },
          skill_samples: skillSamples },
      ],
      verdicts: [{ ...evalSummary.verdicts[0], variant: 'variant-a' }],
    })
  }

  test('names the edited skill and points to the Skills page instead of applying a model', async () => {
    skillRun(28)
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('verdict-4')).toBeInTheDocument())
    expect(screen.getByTestId('verdict-4')).toHaveTextContent('edited review skill against the review skill as it was when the run started')
    expect(screen.getByTestId('apply-4')).toBeDisabled()
    expect(screen.getByTestId('apply-blocker-4')).toHaveTextContent('Save it from the Skills page')
    expect(screen.getByTestId('skill-samples-row')).toHaveTextContent('28 of 36')
    expect(screen.queryByTestId('skill-unused-4')).not.toBeInTheDocument()
  })

  test('warns when no sample reached the skill', async () => {
    skillRun(0)
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('skill-unused-4')).toBeInTheDocument())
    expect(screen.getByTestId('skill-unused-4')).toHaveTextContent('says nothing about the edit')
  })

  test('two candidates for one skill are told apart by name', async () => {
    const frozen = [{ name: 'review', payload: 'x' }]
    withSummary({
      variants: [
        { ...evalSummary.variants[0], overlay: { skills: frozen } },
        { ...evalSummary.variants[1], name: 'shorter', overlay: { skill: 'review', skills: frozen }, skill_samples: 3 },
        { ...evalSummary.variants[1], variant_id: 5, name: 'stricter', overlay: { skill: 'review', skills: frozen }, skill_samples: 3 },
      ],
      verdicts: [{ ...evalSummary.verdicts[0], variant: 'shorter' }],
    })
    render(EvalResults, { props: { run: RUN, agent: AGENT } })

    await waitFor(() => expect(screen.getByTestId('verdict-4')).toBeInTheDocument())
    expect(screen.getByTestId('verdict-4')).toHaveTextContent('edited review skill (shorter)')
    expect(screen.getByTestId('objective-table')).toHaveTextContent('edited review skill (stricter)')
  })

  test('a model-only run shows no skill row', async () => {
    render(EvalResults, { props: { run: RUN, agent: AGENT } })
    await waitFor(() => expect(screen.getByTestId('objective-table')).toBeInTheDocument())
    expect(screen.queryByTestId('skill-samples-row')).not.toBeInTheDocument()
  })
})
