package problems

import (
	"encoding/json"
	"slices"
	"strings"
)

// specToFill is a spec file with the parts in capitals still to write.
const specToFill = `# The tests of a task, and what a change that passes them may touch. Fill in what is in
# capitals.
apiVersion: ` + APIVersion + `
kind: ` + Kind + `
metadata:
  name: {{task}}
  # If the spec has a demo (see the end): the same as a short film for somebody who doesn't
  # know the item, before the change and with it. A line is a piece of one that the test
  # prints, copied as it is, and "look" says what it means, in words that somebody would use
  # who has never seen the code. Leave out "before" if the test doesn't build without the
  # change.
  # labels:
  #   story: |
  #     problem: [WHAT HAPPENED TO SOMEBODY, WHAT THEY COULD NOT DO]
  #     before:
  #     - line: PRINTED WITHOUT IT
  #     after:
  #     - line: PRINTED WITH THE CHANGE
  #       look: WHAT IT MEANS
spec:
  problem: {{problem}}
  title: {{title}}
  # A short label that tasks about the same part share, such as firestore or desk.
  area: AREA
  # One sentence for whoever approves the change: what people notice of it.
  says: WHAT PEOPLE NOTICE
  brief:
    # For whoever makes the change: what is true once it is done, and not how to do it.
    objective: >-
      WHAT IS TRUE THEN
    # How anyone can tell. Each clause names the tests that check it.
    doneWhen:
    - id: ID
      text: WHAT THE TESTS SHOW
      tests: [TestNAME]
  # The commit that you wrote the tests against.
  base: COMMIT
  # The only files that the change may touch. A * is any part of one name, and a ** any number
  # of directories. Tests, testdata and .github are never among them.
  allowedPaths:
  - DIRECTORY/*.go
  tests:
    # Only for tests in TypeScript or JavaScript, by node:test: their files are called
    # NAME.test.ts, and a test in a suite is suite/test.
    # runner: node
    # Where the checker puts each file in the repository, where it is beside this one, and
    # the sha256 of its bytes in hex, which flyerbase problems pin puts here.
    files:
    - path: DIRECTORY/NAME_test.go
      source: testdata/NAME_test.go
      sha256: SHA256
      # Only for a file that takes the place of one that the repository has: the sha256 of
      # that one, which pin puts here too, and the tests of it that go away, if any do.
      # replaces: SHA256
      # drops: {tests: [TestNAME], why: WHY}
    # These fail on the base, and pass once the task is done. A subtest is TestNAME/subtest.
    # Each check runs every test of these packages a few times, and the others have to go on
    # passing.
    mustPass:
    - package: ./DIRECTORY
      tests: [TestNAME]
    # Other packages whose tests pass on the base and have to go on passing.
    keepPassing:
    - ./DIRECTORY/...
  # How long the tests of one package may take: at most 1h. The checker can need three times
  # as long for them as your machine.
  timeout: 10m
  # If there is something to see, a must-pass test that shows it the way people meet it: a
  # command and what it prints, a request and its answer. It prints that before it checks it,
  # since what it prints on the base is the "before", and it prints the same each time.
  # demo:
  #   watch: WHAT TO LOOK AT
  #   package: ./DIRECTORY
  #   test: TestNAME
`

// SpecToFill is a spec file for a task that has none yet, with its name, its
// problem and its title in it, for whoever writes its tests to fill in.
func SpecToFill(problem, task, title string) string {
	var quoted strings.Builder // as JSON, which YAML reads the same way
	enc := json.NewEncoder(&quoted)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(title)
	return strings.NewReplacer("{{task}}", task, "{{problem}}", problem, "{{title}}", strings.TrimSpace(quoted.String())).Replace(specToFill)
}

// toFill are the sentences of specToFill that its writer has to replace, and
// that would hold together as they are.
var toFill = []string{"WHAT PEOPLE NOTICE", "WHAT IS TRUE THEN", "WHAT THE TESTS SHOW", "WHAT TO LOOK AT",
	"WHAT HAPPENED TO SOMEBODY", "WHAT THEY COULD NOT DO", "PRINTED WITHOUT IT", "PRINTED WITH THE CHANGE", "WHAT IT MEANS"}

// unfilled is the first of those that a spec still has, or "".
func (l Loaded) unfilled() string {
	said := []string{l.Spec.Says, l.Spec.Brief.Objective}
	for _, c := range l.Spec.Brief.DoneWhen {
		said = append(said, c.Text)
	}
	if d := l.Spec.Demo; d != nil {
		said = append(said, d.Watch)
	}
	if l.Story != nil {
		said = append(said, l.Story.says()...)
	}
	for _, s := range said {
		if slices.Contains(toFill, s) {
			return s
		}
	}
	return ""
}
