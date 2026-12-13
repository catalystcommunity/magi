# 0006 A prompt or harness change needs a comparison verdict

Status: accepted

## Decision

A change to a prompt, a tool description, the persona turn, or the coding
harness is kept only with a verdict: pass or fail. One command makes the
verdict. It runs the eval cases on the version before the change (the
baseline) and on the version with the change (the candidate), with the
same local model, and compares them.

- Core cases have a floor. A candidate that fails a core case that the
  baseline passes gets "fail", whatever the total is.
- Assertions on effects come first: which tools ran, what was stored,
  what was posted. A model judge is used only for what an assertion
  cannot test, and a judge cannot change a failed assertion to a pass.
- The verdict states the number of runs. A difference that is smaller
  than the difference between two runs of the baseline is "no change".
- The verdict of the coding harness also shows the cost of each side. A
  harness change can keep the score and double the cost, so a person
  judges it by score and by cost. The cost does not change the verdict.
- A change that repairs a defect of the harness is kept with the verdict
  "pass". It is also kept with "no change" when the candidate fails no
  floor case. A change that adds a behavior is kept only with "pass".
  Example: the harness sends back a tool call that has a compaction stub
  as an argument. This change repairs a defect. Its verdict was "no
  change": difference -0.07, spread 0.72, no failed floor case. The stub
  calls came in one of the two candidate rounds only. The change is kept.
  The work-tree guard also repairs a defect: the old rule did not see
  edits made with bash. Its verdict was "no change": difference +0.40,
  spread 0.72, no failed floor case. The change is kept.
  The error-repeat guard also repairs a defect: it counted the same error
  over the whole run. Its verdict was "no change": difference -0.09,
  spread 0.19, no failed floor case. The change is kept.
  The no-edit note of the apprentice guards that also tells when the run
  stops ("The run stops when no file changes in the next N steps.") adds
  a behavior. Its verdict was "no change": difference +0.13, spread 0.19,
  no failed floor case. The candidate stopped no run with the no-progress
  rule (the baseline: 2 of 4 runs), but it used 19% more minutes and 48%
  more prompt tokens. The change is not kept. Only more runs can show the
  effect.
- The eval runs use only local models, on an inference server that
  serves no other traffic.

## Reason

Magi has eval suites, but none gives pass or fail for a change. A change
that Magi makes to its own prompts then has no gate, and a person must
judge it. The goal is that a person does not need to.

## Done when

- The command exists and gives a verdict for the persona turn. Done:
  `evals/turn/verdict.py` (`evals/turn/README.md`).
- The command gives a verdict for the coding harness. Partly done:
  `evals/coding/verdict.py` gives the verdict from the probe results of
  baseline runs and candidate runs (`evals/coding/README.md`). It also
  shows the cost of each side: minutes, model calls, tool calls, and
  tokens. The cost does not change the verdict. A person still starts the
  runs of each version through an installation.
- The code-change workflow runs the verdict for a change that touches a
  prompt or the persona turn, and shows the verdict with the diff. Not
  done.
