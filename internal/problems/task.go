package problems

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// TasksDir holds a repository's task specs, one directory per task:
// TasksDir/<problem>/<task>/task.yaml, with its locked tests beside it.
const TasksDir = "problems"

// SpecFile is the name of the spec file in a task's directory.
const SpecFile = "task.yaml"

var taskDirRE = regexp.MustCompile(`^` + TasksDir + `/([a-z0-9]([-a-z0-9]*[a-z0-9])?)/([a-z0-9]([-a-z0-9]*[a-z0-9])?)$`)

// TaskFromBody finds the task a pull request hands in to, from a line
// "Task: problems/<problem>/<task>" in its body, and returns that task's
// directory. A line is a task line when, after spaces and tabs, it starts
// with "task:" in any case. The CI guard tests the same thing (grep -i
// '^[[:blank:]]*task:'), so the two never disagree about what is a hand-in.
// TaskFromBody returns "" when no line is a task line, and an error when one
// doesn't name a task directory or two name different ones, so a typo fails
// loudly instead of skipping the check.
func TaskFromBody(body string) (string, error) {
	const key = "task:"
	var dir string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimLeft(line, " \t")
		if len(line) < len(key) || !strings.EqualFold(line[:len(key)], key) {
			continue
		}
		d := strings.TrimSpace(line[len(key):])
		if !taskDirRE.MatchString(d) {
			return "", fmt.Errorf("%q doesn't name a task: want Task: %s/<problem>/<task>", strings.TrimSpace(line), TasksDir)
		}
		if dir != "" && d != dir {
			return "", fmt.Errorf("the body names two tasks, %s and %s", dir, d)
		}
		dir = d
	}
	return dir, nil
}

// LoadTaskDir loads the spec in a task directory of the repository at repo,
// such as problems/flyerbase/lease-expiry, and checks that the spec names
// the same problem and task as its directory, so the task a pull request
// declares is the task it is checked against.
func LoadTaskDir(repo, dir string) (Loaded, error) {
	m := taskDirRE.FindStringSubmatch(dir)
	if m == nil {
		return Loaded{}, fmt.Errorf("%w: %q is not a task directory: want %s/<problem>/<task>", ErrSpec, dir, TasksDir)
	}
	l, err := Load(filepath.Join(repo, filepath.FromSlash(path.Join(dir, SpecFile))))
	if err != nil {
		return Loaded{}, err
	}
	if problem, task := m[1], m[3]; l.Spec.Problem != problem || l.Metadata.Name != task {
		return Loaded{}, fmt.Errorf("%w %s: names problem %q and task %q, but its directory says %q and %q",
			ErrSpec, l.File, l.Spec.Problem, l.Metadata.Name, problem, task)
	}
	return l, nil
}
