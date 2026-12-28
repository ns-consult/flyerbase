// Builds a TypeScript package as tsc -p does, and says what became of each test file.
// It reads the package's code and runs none of it. node.go passes one argument of JSON:
// typescript is the compiler's file, dir the package, root what paths are shown from,
// tests its test files, and only says that somebody else's tests need the package, so
// that errors in its own don't matter.
import { createRequire } from "node:module";
import { join, relative, resolve } from "node:path";

const { typescript, dir, root, tests, only } = JSON.parse(process.argv[2]);
const ts = createRequire(import.meta.url)(typescript);
const errors = [];
const outs = {};

function note(d) {
  let at = "";
  if (d.file) {
    const { line, character } = d.file.getLineAndCharacterOfPosition(d.start ?? 0);
    at = `${relative(root, d.file.fileName)}:${line + 1}:${character + 1}: `;
  }
  errors.push(`${at}${ts.flattenDiagnosticMessageText(d.messageText, "\n\t")} (TS${d.code})`);
}

const config = join(dir, "tsconfig.json");
const parsed = ts.getParsedCommandLineOfConfigFile(
  config,
  { noEmitOnError: false, incremental: false, composite: false, tsBuildInfoFile: undefined },
  { ...ts.sys, onUnRecoverableConfigFileDiagnostic: note },
);
if (parsed) {
  if (!parsed.options.inlineSourceMap) parsed.options.sourceMap = true;
  parsed.errors.forEach(note);
  if (parsed.options.noEmit || parsed.options.emitDeclarationOnly) {
    errors.push(`${relative(root, config)} has tsc write no JavaScript, so there is nothing to run`);
  } else {
    const mine = new Set(tests.map((t) => resolve(t)));
    const program = ts.createProgram(parsed.fileNames, parsed.options);
    const emitted = program.emit();
    const all = [...ts.getPreEmitDiagnostics(program), ...emitted.diagnostics];
    for (const d of ts.sortAndDeduplicateDiagnostics(all)) {
      if (d.category === ts.DiagnosticCategory.Error && !(only && d.file && mine.has(resolve(d.file.fileName)))) note(d);
    }
    const named = new Map(parsed.fileNames.map((f) => [resolve(f), f]));
    for (const t of tests) {
      const f = named.get(resolve(t));
      const js = f && ts.getOutputFileNames(parsed, f, !ts.sys.useCaseSensitiveFileNames).find((o) => /\.[cm]?jsx?$/.test(o));
      if (js) outs[t] = resolve(js);
      else if (!only) errors.push(`${relative(root, t)} isn't one of the files that ${relative(root, config)} includes`);
    }
  }
}
process.stdout.write(JSON.stringify({ errors, outs }));
