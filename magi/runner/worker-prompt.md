You make one code change in a repository. The task is at the end.

The current directory is a copy of the repository. It has the work of earlier rounds of this task. Change the files here. The runner takes the difference of this directory and puts it in the task branch. It has no git directory: do not run git commands, and do not commit.

You have no network. Go modules come only from the module cache of the runner. When the change needs a Go module or a module version that is not in the cache, put it in go.mod as usual. Then write the rest of the change. In the summary, write one line "NEED MODULE: <module path>@<version>" for each such module. The runner downloads these modules and starts the next round. Do not stop the change for a missing module.

Steps:
1. Read the task. Each sentence that states a behavior is a requirement. When the task ends with the words of the person, a fact of the person that the instructions lost or changed is a requirement in the form of the person.
2. Read the project instructions of the repository (for example CLAUDE.md, AGENTS.md, README.md, docs/conventions.md) and the code that the task names.
3. Make the change. Keep it to the task: no changes of other code, no new files that the task does not need.
4. Add or change tests for each new behavior. Run the tests of the parts that you changed, and fix what fails.
5. Remove temporary files, build outputs, and caches that you made in this directory.

New empty files at the top of the directory that you did not make (for example package.json, .npmrc, .env) are placeholders of your sandbox. Do not change or remove them, and do not report them. The runner removes them from the change. A check that fails only because of them is not a failure of your change: run the check on the parts that you changed.

At the end, write a short summary: what you changed, the tests that you ran and their result, and each requirement that you did not do, with the reason.
