// Reads TypeScript and JavaScript files for what a reviewer looks at first and for their
// statements, and runs none of it (nodeplaces.go). It takes one argument of JSON:
// typescript is the compiler's file and files are the ones to read.
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";

const { typescript, files } = JSON.parse(process.argv[2]);
const ts = createRequire(import.meta.url)(typescript);
const K = ts.SyntaxKind;

const compares = new Set([
  K.EqualsEqualsToken, K.EqualsEqualsEqualsToken, K.ExclamationEqualsToken, K.ExclamationEqualsEqualsToken,
  K.LessThanToken, K.LessThanEqualsToken, K.GreaterThanToken, K.GreaterThanEqualsToken,
]);
const comparing = new Set(["startsWith", "endsWith", "includes", "indexOf", "lastIndexOf", "match", "matchAll", "search", "test", "localeCompare", "has"]);
const modules = {
  child_process: "starts another program", worker_threads: "starts a thread", cluster: "starts another program",
  vm: "runs text as code", module: "changes how modules load", inspector: "looks into the running program",
  test: "uses the test runner outside a test", "test/reporters": "uses the test runner outside a test",
  assert: "uses assertions outside a test", "assert/strict": "uses assertions outside a test",
  fs: "reads or changes files", "fs/promises": "reads or changes files", v8: "looks into the running program",
  async_hooks: "looks into the running program", diagnostics_channel: "listens to Node itself", "inspector/promises": "looks into the running program",
};
const ofProcess = {
  env: "reads the environment", exit: "ends the process", reallyExit: "ends the process", abort: "ends the process", kill: "ends a process",
  argv: "reads the command line", execArgv: "reads the command line", stdout: "writes to the process's own output",
  stderr: "writes to the process's own output", on: "listens to the process", once: "listens to the process", binding: "reaches into Node",
  exitCode: "sets how the process ends",
};
const globals = new Set(["globalThis", "window", "global", "self"]);

function read(path) {
  const text = readFileSync(path, "utf8");
  const file = ts.createSourceFile(path, text, ts.ScriptTarget.Latest, true);
  const at = (pos) => file.getLineAndCharacterOfPosition(pos);
  const finds = [], strings = [], statements = [], consts = new Map();
  const rare = (n, what) => finds.push({ kind: "rarely-needed", what, line: at(n.getStart(file)).line + 1 });

  // The text of an expression that spells out a value, and a string's own value.
  function fixed(n, depth = 0) {
    if (depth > 8) return;
    if (ts.isStringLiteralLike(n)) return { text: JSON.stringify(n.text), value: n.text };
    if (ts.isNumericLiteral(n) || n.kind === K.BigIntLiteral || n.kind === K.RegularExpressionLiteral) return { text: n.getText(file) };
    if (ts.isParenthesizedExpression(n) || ts.isAsExpression(n)) return fixed(n.expression, depth + 1);
    if (ts.isPrefixUnaryExpression(n)) {
      const v = fixed(n.operand, depth + 1);
      return v && { text: ts.tokenToString(n.operator) + v.text };
    }
    if (ts.isBinaryExpression(n)) {
      const a = fixed(n.left, depth + 1), b = fixed(n.right, depth + 1);
      return a && b && { text: a.text + n.operatorToken.getText(file) + b.text };
    }
    if (ts.isIdentifier(n) && consts.has(n.text)) {
      const v = fixed(consts.get(n.text), depth + 1);
      return v && { ...v, name: n.text };
    }
  }
  function compared(n) {
    if (ts.isArrayLiteralExpression(n)) return n.elements.forEach(compared);
    const v = fixed(n);
    if (v) finds.push({ kind: "fixed-value", ...v, line: at(n.getStart(file)).line + 1 });
  }
  function imports(n, name) {
    const why = modules[name.replace(/^node:/, "")];
    if (why) rare(n, `${why} (${name})`);
  }
  function assigned(n) {
    // globalThis.x = ..., X.prototype.y = ...
    let to = n;
    while (ts.isPropertyAccessExpression(to) || ts.isElementAccessExpression(to)) {
      if (ts.isPropertyAccessExpression(to) && to.name.text === "prototype") return rare(n, "changes what other code uses (prototype)");
      to = to.expression;
      if (ts.isIdentifier(to) && globals.has(to.text)) return rare(n, `changes what other code uses (${to.text})`);
    }
  }
  function collect(n) {
    if (ts.isVariableDeclaration(n) && ts.isIdentifier(n.name) && n.initializer && n.parent.flags & ts.NodeFlags.Const) consts.set(n.name.text, n.initializer);
    if (ts.isStringLiteralLike(n) && !ts.isImportDeclaration(n.parent)) strings.push(n.text);
    ts.forEachChild(n, collect);
  }
  function visit(n) {
    if (ts.isBinaryExpression(n)) {
      const op = n.operatorToken.kind;
      const type = ts.isTypeOfExpression(n.left) || ts.isTypeOfExpression(n.right);
      if (compares.has(op) && !type) compared(n.left), compared(n.right);
      if (op >= K.FirstAssignment && op <= K.LastAssignment) assigned(n.left);
    } else if (ts.isCaseClause(n)) compared(n.expression);
    else if (ts.isImportDeclaration(n) && ts.isStringLiteral(n.moduleSpecifier)) imports(n, n.moduleSpecifier.text);
    else if (ts.isCallExpression(n) || ts.isNewExpression(n)) {
      const f = n.expression, args = n.arguments ?? [];
      if (f.kind === K.ImportKeyword || (ts.isIdentifier(f) && f.text === "require")) {
        if (args[0] && ts.isStringLiteralLike(args[0])) imports(n, args[0].text);
        else rare(n, "loads a module by a name it works out (import)");
      } else if (ts.isIdentifier(f) && (f.text === "eval" || f.text === "Function")) rare(n, `runs text as code (${f.text})`);
      else if (ts.isPropertyAccessExpression(f)) {
        if (comparing.has(f.name.text)) compared(f.expression), args.forEach(compared);
        if (["defineProperty", "defineProperties", "assign", "setPrototypeOf"].includes(f.name.text) && args[0]) {
          if (ts.isIdentifier(args[0]) && globals.has(args[0].text)) rare(n, `changes what other code uses (${args[0].text})`);
          else if (/\.prototype$/.test(args[0].getText(file))) rare(n, "changes what other code uses (prototype)");
        }
      } else if (ts.isIdentifier(f) && f.text === "setTimeout" && args[1] && fixed(args[1])) rare(n, "waits a fixed time (setTimeout)");
    } else if (ts.isPropertyAccessExpression(n) && ts.isIdentifier(n.expression) && n.expression.text === "process" && Object.hasOwn(ofProcess, n.name.text)) {
      rare(n, `${ofProcess[n.name.text]} (process.${n.name.text})`);
    } else if (n.kind === K.AnyKeyword) rare(n, "turns type checks off (any)");
    ts.forEachChild(n, visit);
  }

  // Whether a statement only passes on the error that was just caught or checked.
  function passesOn(s) {
    if (!ts.isThrowStatement(s) || !ts.isIdentifier(s.expression)) return false;
    for (let p = s.parent; p && !ts.isFunctionLike(p); p = p.parent) {
      if (ts.isCatchClause(p)) return p.variableDeclaration?.name.getText(file) === s.expression.text;
    }
    return false;
  }
  function add(s, decl) {
    const from = at(s.getStart(file));
    statements.push({ line: from.line + 1, col: from.character + 1, end: at(s.getEnd()).line + 1, decl, passesOn: passesOn(s) });
  }
  function list(n, decl) {
    const body = ts.isBlock(n) || ts.isCaseOrDefaultClause(n) ? n.statements : [];
    // An if or a loop can have one statement without braces, and an arrow function an expression.
    const single = ts.isIfStatement(n) ? [n.thenStatement, n.elseStatement] : ts.isIterationStatement(n, false) ? [n.statement] : ts.isArrowFunction(n) ? [n.body] : [];
    for (const s of [...body, ...single.filter((x) => x && !ts.isBlock(x))]) {
      if (counts(s)) add(s, decl);
    }
    ts.forEachChild(n, (c) => list(c, decl));
  }
  function counts(s) {
    return !(ts.isBlock(s) || ts.isFunctionDeclaration(s) || ts.isClassDeclaration(s) || ts.isInterfaceDeclaration(s) || ts.isTypeAliasDeclaration(s) ||
      ts.isImportDeclaration(s) || ts.isExportDeclaration(s) || ts.isEmptyStatement(s) || ts.isModuleDeclaration(s) || ts.isLabeledStatement(s) ||
      s.modifiers?.some((m) => m.kind === K.DeclareKeyword));
  }

  collect(file);
  visit(file);
  for (const m of text.matchAll(/@ts-(ignore|nocheck|expect-error)\b|eslint-disable|(?:c8|v8|istanbul|node:coverage) (?:ignore|disable)/g)) {
    const { line } = at(m.index);
    finds.push({ kind: "rarely-needed", what: `turns a check off (${m[0]})`, line: line + 1 });
  }
  file.statements.forEach((s, i) => {
    if (counts(s)) add(s, i);
    list(s, i);
  });
  statements.sort((a, b) => a.line - b.line || a.col - b.col);
  return { finds, strings, statements };
}

process.stdout.write(JSON.stringify(files.map(read)));
