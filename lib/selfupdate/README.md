# selfupdate

Keeps the releases of a program that Magi updates on the machines of its
fleet: the runner (`magi/runner`) and the inference host
(`primitives/inference`).

- `Dir` is the state directory of the program: `releases/<version>/`,
  `current`, `trial`, `healthy`, and `update-error`. `current` is a link to
  a release directory, or on Windows a file with the version, because a
  link needs a privilege there.
- `Pack` and `Unpack` write and read a package: a gzip tar file with the
  program and its files. The same files give the same bytes.
  `CheckDigest` checks a package against the digest of Magi.
- `Dir.Begin` starts the trial of a new release: the program then exits
  with `ExitRestart`.
- `Supervisor` runs the current release, and goes back to the old release
  when the new one exits two times, or is not healthy in the trial time.
  The program marks a release healthy after its first hello to Magi
  (`Dir.MarkHealthy`). At the end, the supervisor closes the standard
  input of the program and sends SIGTERM where the system has it
  (`StopOnEOF`).

Each release has its own directory, so an update never writes the file
of a program that runs.

Tests: `go test ./...` (the supervisor tests use shell scripts and do not
run on Windows).
