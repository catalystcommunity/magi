package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// A step that lost its worker runs again (docs/decisions/0020). The files
// of the work stay in the environment, but the step starts at its start.
// This file keeps what a step did, so that the next attempt of the same
// step goes on from there: the plan of the planner, and the parts of the
// check step that are done for the same files.
//
// The records are files in the directory of the environment on the
// runner. They go away with the environment. Only an attempt after the
// first one reads them: the first attempt of a step is a new entry of the
// step (a new work round, a decision of a person), and it does all its
// work.

// again tells if the step of a is an attempt after the first one: its
// worker was lost, or the step asked for a retry.
func again(a magiapi.RunnerAssignment) bool { return a.Attempt > 1 }

func (r *Runner) resumeFile(env, name string) string {
	return filepath.Join(r.Boxes.Dir(env), "resume-"+name+".json")
}

func (r *Runner) loadResume(env, name string, v any) bool {
	if r.Boxes == nil {
		return false
	}
	b, err := os.ReadFile(r.resumeFile(env, name))
	return err == nil && json.Unmarshal(b, v) == nil
}

func (r *Runner) saveResume(env, name string, v any) {
	if r.Boxes == nil {
		return
	}
	b, _ := json.Marshal(v)
	if err := os.WriteFile(r.resumeFile(env, name), b, 0o600); err != nil {
		r.Log.Warn("keep the state of a step", "env", env, "name", name, "err", err)
	}
}

// planRecord is the plan that the planner wrote for one work step.
type planRecord struct {
	Plan string `json:"plan"`
}

// checkRecord is what the check step did for one state of the files.
type checkRecord struct {
	// Tree names the files (treeOf) after the check command passed.
	Tree string `json:"tree"`
	// Output is the output of the check command that passed.
	Output string `json:"output"`
	// Checker and Review are set when that part is done.
	Checker *checkerRecord `json:"checker,omitempty"`
	Review  *reviewRecord  `json:"review,omitempty"`
}

type checkerRecord struct {
	Must string `json:"must"`
	Edge string `json:"edge"`
	Err  string `json:"err,omitempty"`
}

type reviewRecord struct {
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}

// treeOf gives a name for the files of the work directory as they are
// now: the Git tree of all files that a commit of them has. It is the
// same before and after the commit of the check step. It uses its own
// index file, so the index of the repository does not change. "" means
// that there is no name, and nothing of an earlier attempt is used.
func (r *Runner) treeOf(ctx context.Context, env, workdir string) string {
	res, err := r.exec(ctx, env, workdir, `set -e
i=$(mktemp)
cp "$(git rev-parse --git-dir)/index" "$i" 2>/dev/null || true
GIT_INDEX_FILE="$i" git add -A >/dev/null 2>&1
GIT_INDEX_FILE="$i" git write-tree
rm -f "$i"`, 120000)
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	t := strings.TrimSpace(string(res.Stdout))
	if len(t) < 40 || strings.ContainsAny(t, " \n") {
		return ""
	}
	return t
}

// resumeNote tells the apprentice of an attempt after the first one that
// the work is not new.
const resumeNote = "THIS WORK STARTED BEFORE. The process of the work stopped (a part of the system started again), and this is the same task from its start. " +
	"The files in the work directory have the work that was done until then. First read `git status` and the diff against the base commit to see what is there. " +
	"Then do only what is missing, and finish. Do not do work a second time that the files have already.\n\n"

// updateRecord tells that an update gave back an attempt of a step
// (giveBackLong), after Minutes of work.
type updateRecord struct {
	Attempt uint64 `json:"attempt"`
	Minutes int    `json:"minutes"`
}

// updateNote tells the worker of the attempt after one that an update
// gave back that its round stopped for the update. It goes before
// resumeNote. It is "" for each other attempt.
func (r *Runner) updateNote(a magiapi.RunnerAssignment) string {
	var u updateRecord
	if !r.loadResume(a.Vars["environment"], "update-"+a.Step, &u) || u.Attempt+1 != a.Attempt {
		return ""
	}
	return fmt.Sprintf("Your earlier round stopped for an update of the runner after %d minutes. The work tree has your changes so far; continue from them.\n\n", u.Minutes)
}

// earlierSteps gives the tool calls of a transcript of the apprentice, one
// line for each, the last max of them. A file that is not there or that
// cannot be read gives "".
func earlierSteps(path string, max int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var lines []string
	for _, l := range strings.Split(string(b), "\n") {
		var e struct {
			Kind      string `json:"kind"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if json.Unmarshal([]byte(l), &e) != nil || e.Kind != "tool_call" || e.Name == "" {
			continue
		}
		args := strings.Join(strings.Fields(e.Arguments), " ")
		if len(args) > 160 {
			args = args[:160] + "..."
		}
		lines = append(lines, "- "+e.Name+" "+args)
	}
	if len(lines) > max {
		lines = lines[len(lines)-max:]
	}
	return strings.Join(lines, "\n")
}
