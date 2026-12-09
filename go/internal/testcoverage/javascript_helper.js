// Executed by node, never imports project modules. Only tool dependencies load.
const fs = require('fs');
const path = require('path');
const {createRequire} = require('module');
const entry = process.argv[1];
const mode = process.argv[2];

function tool(name) {
  const queue = [entry];
  const seen = new Set();
  while (queue.length) {
    const file = queue.shift();
    const req = createRequire(fs.realpathSync(file));
    try { return req(name); } catch (error) {
      if (error.code !== 'MODULE_NOT_FOUND' && error.code !== 'ERR_PACKAGE_PATH_NOT_EXPORTED') throw error;
    }
    let dir = path.dirname(fs.realpathSync(file));
    while (!fs.existsSync(path.join(dir, 'package.json'))) {
      if (path.dirname(dir) === dir) break;
      dir = path.dirname(dir);
    }
    if (seen.has(dir)) continue;
    seen.add(dir);
    const manifest = JSON.parse(fs.readFileSync(path.join(dir, 'package.json'), 'utf8'));
    for (const dependency of Object.keys(manifest.dependencies || {})) {
      try { queue.push(req.resolve(dependency)); } catch (_) { /* optional dependency */ }
    }
  }
  throw new Error(name + ' could not be resolved from Jest dependencies');
}

function walk(node, visit) {
  if (!node || typeof node !== 'object') return;
  if (Array.isArray(node)) { node.forEach(child => walk(child, visit)); return; }
  if (node.type) visit(node);
  for (const key of Object.keys(node)) {
    if (!['loc', 'start', 'end', 'tokens', 'comments'].includes(key)) walk(node[key], visit);
  }
}

function chain(node) {
  if (!node) return [];
  if (node.type === 'Identifier') return [node.name];
  if (node.type === 'CallExpression' || node.type === 'TaggedTemplateExpression') return chain(node.callee || node.tag);
  if (node.type === 'MemberExpression' && !node.computed) {
    const base = chain(node.object);
    return base.length ? [...base, node.property.name] : [];
  }
  return [];
}

function validate(parser, file) {
  const ast = parser.parse(fs.readFileSync(file, 'utf8'), {
    sourceType: 'unambiguous', plugins: ['typescript', 'jsx', 'decorators-legacy']
  });
  const helpers = new Map();
  const constants = new Map();
  walk(ast, node => {
    if (node.type === 'FunctionDeclaration' && node.id) helpers.set(node.id.name, node);
    if (node.type === 'VariableDeclarator' && node.id.type === 'Identifier') {
      if (node.init && ['ArrowFunctionExpression', 'FunctionExpression'].includes(node.init.type)) helpers.set(node.id.name, node.init);
      else constants.set(node.id.name, node.init);
    }
  });
  function constant(node, seen = new Set()) {
    if (!node) return false;
    if (['BooleanLiteral', 'NumericLiteral', 'StringLiteral', 'NullLiteral', 'BigIntLiteral', 'RegExpLiteral'].includes(node.type)) return true;
    if (node.type === 'Identifier') {
      if (['undefined', 'NaN', 'Infinity'].includes(node.name)) return true;
      if (seen.has(node.name) || !constants.has(node.name)) return false;
      return constant(constants.get(node.name), new Set([...seen, node.name]));
    }
    if (node.type === 'ArrayExpression') return node.elements.every(n => !n || constant(n, seen));
    if (node.type === 'ObjectExpression') return node.properties.every(n => n.type === 'ObjectProperty' && constant(n.value, seen));
    if (node.type === 'UnaryExpression') return constant(node.argument, seen);
    if (node.type === 'BinaryExpression' || node.type === 'LogicalExpression') return constant(node.left, seen) && constant(node.right, seen);
    if (node.type === 'ConditionalExpression') return constant(node.test, seen) && constant(node.consequent, seen) && constant(node.alternate, seen);
    if (['TSAsExpression', 'TSNonNullExpression', 'TSTypeAssertion'].includes(node.type)) return constant(node.expression, seen);
    if (node.type === 'TemplateLiteral') return node.expressions.every(n => constant(n, seen));
    return false;
  }
  function outcome(body, seen = new Set()) {
    let found = false;
    if (body && body.type === 'Identifier' && helpers.has(body.name)) {
      if (seen.has(body.name)) return false;
      return outcome(helpers.get(body.name).body, new Set([...seen, body.name]));
    }
    walk(body, node => {
      if (node.type !== 'CallExpression') return;
      const names = chain(node.callee);
      if (names[0] === 'assert' && node.arguments.length && !node.arguments.every(n => constant(n))) found = true;
      if (node.callee.type === 'MemberExpression') {
        let object = node.callee.object;
        while (object && object.type === 'MemberExpression') object = object.object;
        if (object && object.type === 'CallExpression' && object.callee.type === 'Identifier' && object.callee.name === 'expect' && object.arguments.length && !constant(object.arguments[0])) found = true;
      }
      if (node.callee.type === 'Identifier' && helpers.has(node.callee.name) && !seen.has(node.callee.name)) {
        const next = new Set([...seen, node.callee.name]);
        if (outcome(helpers.get(node.callee.name).body, next)) found = true;
      }
    });
    return found;
  }
  let cases = 0;
  walk(ast, node => {
    if (node.type !== 'CallExpression' && node.type !== 'TaggedTemplateExpression') return;
    const names = chain(node.callee || node.tag);
    const root = names[0];
    if (['xit', 'xtest', 'xdescribe', 'fit', 'fdescribe'].includes(root)) throw new Error('disabled or focused Jest test: ' + root);
    if (!['it', 'test', 'describe'].includes(root)) return;
    if (names.some(n => ['skip', 'todo', 'only', 'failing'].includes(n))) throw new Error('disabled or focused Jest test: ' + names.join('.'));
    // each(table) and each`table` are builders, the outer invocation is the case.
    if (node.type !== 'CallExpression' || root === 'describe') return;
    if (names.includes('each') && node.callee.type === 'MemberExpression' && node.callee.property.name === 'each') return;
    const callback = node.arguments[1];
    cases++;
    const body = callback && (callback.body || callback);
    if (!outcome(body)) throw new Error('Jest test lacks a meaningful outcome check');
  });
  if (!cases) throw new Error('no Jest test cases found');
}

try {
  const parser = tool('@babel/parser');
  if (mode === 'validate') {
    for (const file of process.argv.slice(3)) {
      try { validate(parser, file); } catch (error) { throw new Error(file + ': ' + error.message); }
    }
  } else if (mode === 'selected') {
    const input = JSON.parse(fs.readFileSync(0, 'utf8'));
    const matches = tool('jest-util').globsToMatcher(input.patterns);
    const selected = [];
    for (const file of input.files) {
      if ((input.ignore || []).some(pattern => new RegExp(pattern).test(file))) continue;
      const relative = path.relative(input.root, file).split(path.sep).join('/');
      if (!matches(relative)) continue;
      const ast = parser.parse(fs.readFileSync(file, 'utf8'), {sourceType: 'unambiguous', plugins: ['typescript', 'jsx', 'decorators-legacy']});
      function runtime(node) {
        if (node.declare || ['TSInterfaceDeclaration', 'TSTypeAliasDeclaration', 'TSDeclareFunction', 'EmptyStatement'].includes(node.type)) return false;
        if (node.type === 'ImportDeclaration') return node.importKind !== 'type';
        if (node.type === 'ExportNamedDeclaration') return node.exportKind !== 'type' && (node.declaration ? runtime(node.declaration) : true);
        return true;
      }
      if (ast.program.body.some(runtime)) selected.push(file);
    }
    process.stdout.write(JSON.stringify(selected));
  } else throw new Error('unknown JavaScript helper operation');
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
