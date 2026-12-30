// Summarizes vitest JSON reports of the Firebase JS SDK's Firestore tests
// as a Markdown table: the pass rate of each suite, and the failing tests.
//
//   node summarize.mjs lite=lite.json node=node.json browser=browser.json > summary.md
import { existsSync, readFileSync } from 'node:fs';

const rows = [];
const failing = [];
for (const arg of process.argv.slice(2)) {
  const [name, file] = arg.split('=');
  if (!existsSync(file)) {
    // vitest writes its report at the end, so a run that was cut has none.
    rows.push(`| ${name} | | | | didn't finish |`);
    failing.push(`- ${name}: no report`);
    continue;
  }
  const r = JSON.parse(readFileSync(file, 'utf8'));
  const passed = r.numPassedTests;
  const failed = r.numFailedTests;
  const skipped = r.numPendingTests + r.numTodoTests;
  // A test file that does not load counts as one failure.
  const broken = r.testResults.filter(t => t.assertionResults.length === 0 && t.status === 'failed');
  const ran = passed + failed + broken.length;
  rows.push(`| ${name} | ${passed} | ${failed + broken.length} | ${skipped} | ${ran ? ((100 * passed) / ran).toFixed(1) : '0.0'}% |`);
  for (const t of broken) {
    failing.push(`- ${name}: \`${t.name.replace(/.*\/packages\/firestore\//, '')}\` did not load: ${firstLine(t.message)}`);
  }
  for (const t of r.testResults) {
    for (const a of t.assertionResults) {
      if (a.status === 'failed') {
        failing.push(`- ${name}: ${a.fullName}: ${firstLine(a.failureMessages[0])}`);
      }
    }
  }
}

function firstLine(s = '') {
  return s.split('\n')[0].slice(0, 200).replace(/\|/g, '\\|');
}

console.log('| Suite | Passed | Failed | Skipped by the suite | Pass rate |');
console.log('|---|---|---|---|---|');
console.log(rows.join('\n'));
console.log(`\n${failing.length} failing:\n`);
console.log(failing.join('\n'));
