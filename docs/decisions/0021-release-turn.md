# 0021 A release has each change that is on the default branch before it

Status: done

## Decision

A release of Magi must not take out a change that a release before it
put in. The build of a release must have each change that reached the
default branch before the build.

Code gives the turn of a repository to one change at a time:

- A change with the gate `task` merges, builds, and releases before it
  goes to the default branch (record 0018). It takes the turn of its
  repository at the step `merge-turn`, before its merge. It keeps the
  turn until its change is on the default branch, until its merge has a
  conflict, or until the task ends.
- A change with the gate `ci` or `review` releases after the merge of
  its pull request. It takes the turn at the step `rebuild-turn`. Then
  the runner builds the newest default branch (`rebuild`), and
  `pr-release` releases that build.
- A change that does not get the turn waits, and looks again each
  minute. After 30 looks, its person gets a notice.
- A change whose merge has a conflict gives the turn back. It goes back
  to the work step for a rebase (`magi/README.md`, "Code-change
  workflow"), and it takes the turn again at its next merge. A rebase
  round can take hours: the other changes of the repository merge in
  that time.
- A task whose release failed gave the turn back when it ended. When
  an operator starts its release again (`retry-release`), it takes the
  turn again at the step `retry-turn`, before its release or its merge.
- The workflow service gives the turn in one transaction (`complete`
  with `exclusive`). Two processes of Magi in a rollout cannot give it
  two times.

A release step does not replace a release of Magi that succeeded after
the build of the task (`release.kept`). It tells the person.

## Reason

On 2026-12-03, two changes with the gate `task` got their approvals some
minutes apart. Both merged onto the same default branch and built.
The second release was kept, because the first one succeeded after its
build. Its change was on the default branch, but the running Magi did not
have it. The message said that the next release would have it, but no
next release came.

A check of the time of a release cannot tell which changes a build has.
Only the order of the merges can. So code puts the merges and the builds
of a repository in one line.

## Limits

- A task keeps the revision of the workflow of its start. A task that
  started before `merge-turn` existed does not take the turn.
- A runner whose upstream is a mirror of the forge (with a sync delay)
  can build from an old default branch.
- A deployment by hand is not in the line.

## Done when

Two changes of the magi repository that get their approvals at the same
time release one after the other, and the second release has both
changes. The live test shows `merge-wait` with the first task in
`merge.after`.

On 2026-12-03 two such changes got their approvals one after the other.
The first got the turn. The second waited in `merge-wait` two times,
then merged onto the default branch with the first change, and its
release had both changes.

On 2026-12-04 a change with the gate `review` merged on the forge while
a change with the gate `task` had the turn. The first change waited in
`rebuild-wait` three times. Then it got the turn, and the runner built
the newest default branch. That build had both changes, and
`pr-release` released it.
