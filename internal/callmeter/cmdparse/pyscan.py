# cmdparse Python scanner: run as `python3 -c {this file}` by cmdparse.
# stdin:  a JSON list of {"id": str, "code": str}
# stdout: a JSON list of {"id", "calls", "strings", "shell", "error"}, same order.
# A snippet that does not parse carries its error and no calls; any other
# failure exits non-zero with the traceback on stderr, so the Go side marks
# the batch python-error with the cause instead of reading silence.
import ast
import json
import shlex
import sys


def dotted(node):
    if isinstance(node, ast.Name):
        return node.id
    if isinstance(node, ast.Attribute):
        base = dotted(node.value)
        return base + "." + node.attr if base else node.attr
    if isinstance(node, ast.Call):
        base = dotted(node.func)
        return base + "()" if base else ""
    return ""


def const_str(node):
    if isinstance(node, ast.Constant) and isinstance(node.value, str):
        return node.value
    return None


def argv_of(node):
    items = None
    if isinstance(node, (ast.List, ast.Tuple)):
        items = [const_str(e) for e in node.elts]
        if any(i is None for i in items):
            return None
        return items
    text = const_str(node)
    if text is None:
        return None
    try:
        return shlex.split(text)
    except ValueError:
        return [text]


# The calls whose first argument is a command line; sh and tool.bash are the
# shells of an omp eval cell.
SHELLS = {"sh", "tool.bash", "os.system", "os.popen"}


# A command line longer than this is not told: `a = a + a` doubles one each time.
MAX_LINE = 1 << 16


def shell_text(node, names, depth=0):
    """The command line node holds, `$_` where it is no literal; None: unknown."""
    text = line_of(node, names, depth)
    return text if text is None or len(text) <= MAX_LINE else None


def line_of(node, names, depth):
    if node is None or depth > 8:
        return None
    text = const_str(node)
    if text is not None:
        return text
    if isinstance(node, ast.JoinedStr):
        return "".join(const_str(v) if const_str(v) is not None else "$_" for v in node.values)
    if isinstance(node, ast.Name):
        return names.get(node.id)
    if isinstance(node, ast.BinOp):
        left = shell_text(node.left, names, depth + 1)
        if isinstance(node.op, ast.Mod) or left is None:
            return left
        return left + (shell_text(node.right, names, depth + 1) or "$_")
    if isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute):
        return shell_text(node.func.value, names, depth + 1)
    if isinstance(node, (ast.List, ast.Tuple)):
        words = [const_str(e) for e in node.elts]
        return " ".join("$_" if w is None else shlex.quote(w) for w in words)
    if isinstance(node, ast.Dict):
        for key, value in zip(node.keys, node.values):
            if const_str(key) == "command":
                return shell_text(value, names, depth + 1)
    return None


FUNCTIONS = (ast.FunctionDef, ast.AsyncFunctionDef, ast.Lambda)
LOOPS = (ast.For, ast.AsyncFor, ast.While)
TRIES = (ast.Try, getattr(ast, "TryStar", ast.Try))
MATCH = getattr(ast, "Match", ())  # from Python 3.10 on


def bound(nodes, inner=False):
    """Every name nodes give a value, how often; inner: a comprehension's too."""
    count = {}
    for root in nodes:
        own = set()
        if not inner:
            for node in ast.walk(root):
                if isinstance(node, ast.comprehension):
                    own.update(id(target) for target in ast.walk(node.target))
        for node in ast.walk(root):
            names = []
            if id(node) in own:
                continue
            if isinstance(node, ast.Name) and not isinstance(node.ctx, ast.Load):
                names = [node.id]
            elif isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
                names = [node.name]
            elif isinstance(node, ast.ExceptHandler) and node.name:
                names = [node.name]
            elif isinstance(node, ast.arg):
                names = [node.arg]
            elif isinstance(node, ast.alias):
                names = [(node.asname or node.name).split(".")[0]]
            elif isinstance(node, (ast.Global, ast.Nonlocal)):
                names = node.names * 2
            for name in names:
                count[name] = count.get(name, 0) + 1
    return count


class Shells:
    """Follows a snippet as it runs, with the command line each variable holds
    at that point; one that depends on the way taken is unknown."""

    def __init__(self, tree):
        self.found = []
        # What a function sees of the names around it: those given one value ever.
        self.fixed = {}
        self.once = {name for name, n in bound(tree.body).items() if n == 1}
        self.later = []
        self.run(tree.body, {}, True)
        for node in self.later:
            local = bound([node], True)
            names = {k: v for k, v in self.fixed.items() if k not in local}
            body = node.body if isinstance(node.body, list) else [ast.Expr(node.body)]
            self.run(body, names, False)

    def run(self, body, names, top):
        for node in body:
            self.step(node, names, top)

    def step(self, node, names, top):
        if isinstance(node, FUNCTIONS):
            self.later.append(node)
            names.pop(node.name, None)
        elif isinstance(node, ast.ClassDef):
            self.run(node.body, dict(names), False)
        elif isinstance(node, ast.If):
            self.calls(node.test, names)
            self.either(names, [node.body, node.orelse], top)
        elif isinstance(node, LOOPS):
            self.calls(node.test if isinstance(node, ast.While) else node.iter, names)
            self.forget(names, [node])
            self.run(node.body, names, False)
            self.forget(names, [node])
            self.run(node.orelse, names, False)
        elif isinstance(node, (ast.With, ast.AsyncWith)):
            for item in node.items:
                self.calls(item.context_expr, names)
                if item.optional_vars is not None:
                    self.forget(names, [item.optional_vars])
            self.run(node.body, names, top)
        elif isinstance(node, TRIES):
            self.run(node.body, names, False)
            self.forget(names, node.body)
            self.either(names, [node.orelse] + [handler.body for handler in node.handlers], False)
            self.forget(names, node.orelse + node.handlers)
            self.run(node.finalbody, names, False)
        elif isinstance(node, MATCH):
            self.calls(node.subject, names)
            self.forget(names, [node])
            self.either(names, [case.body for case in node.cases] + [[]], False)
        else:
            self.calls(node, names)
            self.assign(node, names, top)

    def either(self, names, ways, top):
        ends = []
        for way in ways:
            end = dict(names)
            self.run(way, end, False)
            ends.append(end)
        same = {k: v for k, v in ends[0].items() if all(end.get(k) == v for end in ends[1:])}
        names.clear()
        names.update(same)

    def assign(self, node, names, top):
        value = None
        if isinstance(node, (ast.Assign, ast.AnnAssign)):
            targets = node.targets if isinstance(node, ast.Assign) else [node.target]
            if all(isinstance(target, ast.Name) for target in targets):
                value = shell_text(node.value, names)
        elif isinstance(node, ast.AugAssign) and isinstance(node.target, ast.Name) and isinstance(node.op, ast.Add):
            value = shell_text(ast.BinOp(node.target, node.op, node.value), names)
        assigned = bound([node])
        self.forget(names, [node])
        if value is None:
            return
        for name in assigned:
            names[name] = value
            if name in self.once:
                self.fixed[name] = value

    def forget(self, names, nodes):
        for name in bound(nodes):
            names.pop(name, None)

    def calls(self, node, names):
        """The calls of one statement or expression; what it binds itself (a
        comprehension's variable, a walrus) is unknown in it."""
        hidden = bound([node], True) if not isinstance(node, (ast.Assign, ast.AnnAssign, ast.AugAssign)) else {}
        seen = {k: v for k, v in names.items() if k not in hidden}
        todo = [node]
        while todo:
            node = todo.pop()
            if isinstance(node, ast.Lambda):
                self.later.append(node)
                continue
            todo.extend(ast.iter_child_nodes(node))
            if not isinstance(node, ast.Call) or not node.args:
                continue
            func = dotted(node.func)
            if func in SHELLS or func.startswith("subprocess."):
                text = shell_text(node.args[0], seen)
                if text:
                    self.found.append((node.lineno, node.col_offset, text))


def shells(tree):
    try:
        return [text for _, _, text in sorted(Shells(tree).found)]
    except RecursionError:
        return []  # nested too deep to follow: the rest of the scan stands


def scan(code):
    tree = ast.parse(code)
    calls = []
    strings = []
    seen = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Constant) and isinstance(node.value, str):
            if node.value not in seen:
                seen.add(node.value)
                strings.append(node.value)
        if not isinstance(node, ast.Call):
            continue
        entry = {
            "func": dotted(node.func),
            "args": [const_str(a) for a in node.args],
            "kwargs": {},
            "recv": None,
            "argv": None,
        }
        for kw in node.keywords:
            if kw.arg is not None and const_str(kw.value) is not None:
                entry["kwargs"][kw.arg] = const_str(kw.value)
        if isinstance(node.func, ast.Attribute) and isinstance(node.func.value, ast.Call):
            entry["recv"] = [const_str(a) for a in node.func.value.args]
        if entry["func"].startswith("subprocess.") and node.args:
            entry["argv"] = argv_of(node.args[0])
        calls.append(entry)
    return calls, strings, shells(tree)


def main():
    snippets = json.load(sys.stdin)
    out = []
    for snip in snippets:
        result = {"id": snip["id"], "calls": [], "strings": [], "shell": [], "error": ""}
        try:
            result["calls"], result["strings"], result["shell"] = scan(snip["code"])
        except SyntaxError as exc:
            result["error"] = "SyntaxError: %s (line %s)" % (exc.msg, exc.lineno)
        except (ValueError, RecursionError, MemoryError) as exc:
            result["error"] = "%s: %s" % (type(exc).__name__, exc)
        out.append(result)
    json.dump(out, sys.stdout)


main()
