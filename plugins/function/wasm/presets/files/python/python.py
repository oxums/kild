# Makes a component from a Python function: checks the entry's syntax, installs
# requirements.txt and lets componentize-py import the function inside a
# WebAssembly sandbox. What went wrong goes to KILD_DIAGNOSTICS, one JSON object
# per line; diagnostics.go reads it. Runs as `python -I`, so nothing of the
# function's is imported here.
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import warnings

APP = os.environ.get("KILD_APP", "/app")
CACHE = os.environ.get("KILD_CACHE", "/kild/cache")
RUN = os.environ.get("KILD_RUN", "/kild/run")
WIT = os.environ.get("KILD_WIT", "/kild/wit")
ENTRY = os.environ["KILD_ENTRY"]
WASM = os.environ["KILD_WASM"]
NO_NETWORK = re.compile(r"NewConnectionError|NameResolutionError|Temporary failure in name resolution|Network is unreachable|Max retries exceeded|ConnectTimeoutError")


def report(message, file="", line=0, column=0, end_line=0, end_column=0, **more):
    entry = {"message": message, "file": file, "line": line, "column": column, "endLine": end_line, "endColumn": end_column, "unit": "char", **more}
    with open(os.environ["KILD_DIAGNOSTICS"], "a", encoding="utf-8") as f:
        f.write("kild-diagnostic: " + json.dumps({k: v for k, v in entry.items() if v}) + "\n")


def syntax(file):
    """Compiles a file of the function's without running it. False: it is broken."""
    try:
        with open(os.path.join(APP, file), "rb") as f:
            source = f.read()
        with warnings.catch_warnings(record=True) as found:
            warnings.simplefilter("always")
            compile(source, file, "exec", dont_inherit=True, flags=0)
        for w in found:
            report(str(w.message), file, w.lineno or 0, severity="warning", code=w.category.__name__)
        return True
    except SyntaxError as e:
        print('%s:%s:%s: %s: %s' % (file, e.lineno, e.offset, type(e).__name__, e.msg), flush=True)
        report(e.msg, file, e.lineno or 0, max(e.offset or 0, 0), max(e.end_lineno or 0, 0), max(e.end_offset or 0, 0), code=type(e).__name__)
    except (ValueError, RecursionError, MemoryError, OverflowError) as e:  # null bytes, nested too deep
        print("%s: %s" % (file, e), flush=True)
        report(str(e) or type(e).__name__, file)
    return False


def sources():
    for folder, folders, files in os.walk(APP):
        folders.sort()
        for name in sorted(files):
            if name.endswith(".py"):
                yield os.path.relpath(os.path.join(folder, name), APP).replace(os.sep, "/")


def run(*command, **options):
    """Runs command, shows what it prints and returns (exit status, output)."""
    child = subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL, **options)
    text, size = [], 0
    for line in child.stdout:
        sys.stdout.buffer.write(line)
        sys.stdout.buffer.flush()
        size += len(line)
        if size < 4 << 20:
            text.append(line.decode("utf-8", "replace").replace("\r\n", "\n"))
    return child.wait(), "".join(text)


# ---- packages ----

def normal(name):
    return re.sub(r"[-_.]+", "-", name).lower()


def requirement(name):
    """The line of requirements.txt that asks for a package; 0: none does."""
    with open(os.path.join(APP, "requirements.txt"), encoding="utf-8", errors="replace") as f:
        for number, line in enumerate(f, 1):
            found = re.match(r"\s*([A-Za-z0-9][A-Za-z0-9._-]*)", line)
            if found and normal(found[1]) == normal(name):
                return number
    return 0


def install():
    """requirements.txt in a folder of the cache, named after what it says; the same
    text never needs the network again. "": there is none. None: it did not work."""
    path = os.path.join(APP, "requirements.txt")
    if not os.path.isfile(path):
        return ""
    with open(path, "rb") as f:
        text = f.read()
    key = hashlib.sha256(text)
    if re.search(rb"(?m)^\s*(-|\.|/)|file:|\\\s*$", text):  # other files count too
        for folder, folders, files in os.walk(APP):
            folders.sort()
            for name in sorted(files):
                with open(os.path.join(folder, name), "rb") as f:
                    key.update(os.path.relpath(f.name, APP).encode("utf-8", "surrogateescape") + b"\0" + hashlib.sha256(f.read()).digest())
    packages = os.path.join(CACHE, "packages")
    target = os.path.join(packages, key.hexdigest())
    if os.path.isdir(target):
        return target
    shutil.rmtree(packages, ignore_errors=True)
    code, out = run(sys.executable, "-I", "-m", "pip", "install", "--only-binary=:all:", "--no-compile", "--no-input", "--disable-pip-version-check",
                    "--root-user-action=ignore", "--progress-bar=off", "--cache-dir", os.path.join(CACHE, "pip"), "--target", target + ".new", "-r", path, cwd=APP)
    if code == 0:
        os.makedirs(target + ".new", exist_ok=True)  # an empty requirements.txt
        os.rename(target + ".new", target)
        return target
    shutil.rmtree(target + ".new", ignore_errors=True)
    if NO_NETWORK.search(out):
        report("the packages of requirements.txt could not be downloaded", "requirements.txt", kind="network")
        return None
    missing = re.search(r"No matching distribution found for ([A-Za-z0-9][A-Za-z0-9._-]*)", out)
    if missing:
        report("pip found no version of %s that it can install here" % missing[1], "requirements.txt", requirement(missing[1]), kind="distribution", name=missing[1])
        return None
    errors = [line.removeprefix("ERROR:").strip() for line in out.splitlines() if line.startswith("ERROR:")]
    where = re.search(r"\(from line (\d+) of ", out)
    report(errors[0] if errors else "pip could not install the packages", "requirements.txt", int(where[1]) if where else 0)
    return None


def native(module, packages):
    """The package that has module as machine code: (its name, the one of requirements.txt that brings it)."""
    if not packages:
        return None
    top = module.replace(".", "/")
    owner, needs = None, {}
    for info in os.listdir(packages):
        if not info.endswith(".dist-info"):
            continue
        name = info.rsplit("-", 2)[0]
        try:
            with open(os.path.join(packages, info, "METADATA"), encoding="utf-8", errors="replace") as f:
                head = f.read().split("\n\n", 1)[0]
            with open(os.path.join(packages, info, "RECORD"), encoding="utf-8", errors="replace") as f:
                files = [line.split(",", 1)[0] for line in f]
        except OSError:
            continue
        found = re.search(r"(?m)^Name: (\S+)", head)
        name = found[1] if found else name
        needs[normal(name)] = {normal(n) for n in re.findall(r"(?m)^Requires-Dist: ([A-Za-z0-9][A-Za-z0-9._-]*)(?![^\n]*extra ==)", head)}
        if any(re.fullmatch(re.escape(top) + r"(/__init__)?(\.[^/]*)?\.(so|pyd)", file) for file in files):
            owner = name
    if not owner:
        return None
    asked = [normal(owner)]  # from the package outwards, until one is in requirements.txt
    for name in asked:
        if requirement(name):
            return owner, name
        asked += [n for n, wants in needs.items() if name in wants and n not in asked]
    return owner, owner


# ---- the function's own errors ----

FRAME = re.compile(r'  File "([^"\n]*)", line (\d+)(?:, in [^\n]*)?')
EXCEPTION = re.compile(r"([A-Za-z_][\w.]*)(?:: ([\s\S]*))?")


def user_file(path):
    """/0/x.py is x.py of the function's folder: componentize-py numbers its -p folders."""
    path = path.replace("\\", "/")
    return path[3:] if path.startswith("/0/") and os.path.isfile(os.path.join(APP, path[3:])) else None


def caret(source, lines):
    """The columns that a traceback marks with ^ under the line it shows."""
    if len(lines) < 2 or not source.isascii() or "\t" in source or not re.fullmatch(r" {4,}[~^]+ *", lines[1]):
        return 0, 0
    indent = len(source) - len(source.lstrip())
    mark = lines[1]
    start = mark.index("^") if "^" in mark else mark.index("~")
    end = mark.rindex("^") if "^" in mark else len(mark.rstrip()) - 1
    return indent + start - 4 + 1, indent + end - 4 + 2


def traceback(text, packages):
    """Reads the last traceback in what componentize-py printed. False: there is none."""
    text = text.split("\n\n\nCaused by:")[0]
    start = text.rfind("Traceback (most recent call last):")
    if start < 0:
        return False
    lines = text[start:].split("\n")[1:]
    place, at = None, 0
    while at < len(lines) and (lines[at].startswith(" ") or not lines[at]):
        frame = FRAME.fullmatch(lines[at])
        at += 1
        if frame and (file := user_file(frame[1])):
            shown = []
            while at < len(lines) and lines[at].startswith("    "):
                shown.append(lines[at])
                at += 1
            line, column, end = int(frame[2]), 0, 0
            with open(os.path.join(APP, file), encoding="utf-8", errors="replace") as f:
                source = f.read().split("\n")
            if 0 < line <= len(source):
                column, end = caret(source[line - 1].rstrip("\r"), shown)
            place = (file, line, column, line if end else 0, end)
    said = EXCEPTION.fullmatch("\n".join(lines[at:]).strip())
    kind, message = (said[1], said[2] or said[1]) if said else ("", "\n".join(lines[at:]).strip() or "the function could not be loaded")
    if "kild: no handler" in message and kind == "RuntimeError":
        report("", ENTRY, kind="handler")
        return True
    if kind.endswith(("SyntaxError", "IndentationError", "TabError")):
        broken = [file for file in sources() if not syntax(file)]
        if broken:
            return True
    more = {"code": kind.rpartition(".")[2]}
    absent = re.search(r"No module named '([^']+)'|cannot import name '([^']+)' from (?:partially initialized module )?'([^']+)'", message)
    if absent:
        module = absent[1] or absent[3] + "." + absent[2]
        found = native(module, packages)
        if found:
            line = requirement(found[1])
            report(message, "requirements.txt" if line else "", line, kind="native", name=found[0], by=found[1] if normal(found[0]) != found[1] else "")
            if not place:
                return True
        elif absent[1]:
            more.update(kind="module", name=module.split(".")[0])
    if place:
        file, line, column, end_line, end_column = place
        report(message, file, line, column, end_line, end_column, **more)
    elif not (absent and found):
        report(message, "", generated=True, **more)
    return True


def main():
    if not syntax(ENTRY):
        return 1
    packages = install()
    if packages is None:
        return 1
    entry = os.path.join("/tmp" if os.name != "nt" else os.environ["TEMP"], "kild-python")
    shutil.rmtree(entry, ignore_errors=True)
    os.makedirs(entry)
    for name in ("kild.py", "kild_entry.py"):
        shutil.copy(os.path.join(RUN, name), entry)
    # The order counts: a traceback names these folders /0, /1 and /2.
    folders = [arg for folder in (APP, entry, packages) if folder for arg in ("-p", folder)]
    tool = shutil.which("componentize-py", path=os.path.dirname(sys.executable)) or "componentize-py"
    code, out = run(tool, "-d", WIT, "-w", "kild:preset/function", "--no-default-registries", "componentize", *folders, "kild_entry", "-o", WASM, cwd=entry)
    if code == 0:
        return 0
    if not traceback(out, packages):
        lines = [line.strip() for line in out.splitlines() if line.strip()]
        report(lines[-1] if lines else "componentize-py ended with status %d" % code, generated=True)
    return code if 0 < code < 256 else 128 - code if -128 < code < 0 else 1


if __name__ == "__main__":
    sys.exit(main())
