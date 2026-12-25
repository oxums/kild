"""Runs the small programs in this folder and writes what they print to <case>.log.

    python record.py <work folder> [language ...]

The logs in the repository were recorded with it on Windows, so the work folder
is written as /app and a runtime's own folder as the one its Linux image has;
nothing else is changed. RUBY and PHP name those programs when they are not on
the PATH. Go, Java, .NET and Rust compile first.
"""
import os, re, shutil, subprocess, sys, pathlib

here = pathlib.Path(__file__).resolve().parent
work = pathlib.Path(sys.argv[1]).resolve()
only = sys.argv[2:]
env = dict(os.environ, NO_COLOR="1", RUST_BACKTRACE="1", GOFLAGS="-buildvcs=false", PYTHONIOENCODING="utf-8", DOTNET_NOLOGO="1",
           DOTNET_CLI_UI_LANGUAGE="en", ELIXIR_ERL_OPTIONS="+fnu", GOTRACEBACK="")
py = pathlib.Path(sys.base_prefix)
ROOTS = [
    (str(work), "/app"),
    (str(py / "Lib"), "/usr/local/lib/python3.%d" % sys.version_info[1]),
    ("C:/Program Files/Go", "/usr/local/go"),
    (str(pathlib.Path.home() / ".rustup"), "/usr/local/rustup"),
]
CSPROJ = """<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><OutputType>Exe</OutputType><TargetFramework>net10.0</TargetFramework>
<Nullable>disable</Nullable><SatelliteResourceLanguages>en</SatelliteResourceLanguages></PropertyGroup></Project>"""


def clean(text):
    text = text.replace("\r\n", "\n").replace("\r", "")
    for root, to in ROOTS:
        parts = [re.escape(p) for p in re.split(r"[\\/]", root)]
        text = re.sub(r"(?i)" + r"[\\/]+".join(parts), lambda _: to, text)
    text = text.replace("file:////app", "file:///app")
    # Windows separators inside the paths that were just renamed, and in Rust's own.
    return re.sub(r"(?:/app|/usr/local|/rustc|\.\\)[^\s\"'()]*", lambda m: m.group(0).replace("\\", "/"), text)


def run(cmd, cwd, out):
    p = subprocess.run(cmd, cwd=cwd, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL, timeout=240)
    text = clean(p.stdout.decode("utf-8", "replace"))
    out.write_text(text, encoding="utf-8", newline="\n")
    print(out.relative_to(here), len(text.splitlines()), "lines, exit", p.returncode)


def sh(cmd, cwd):
    subprocess.run(cmd, cwd=cwd, env=env, check=True, stdin=subprocess.DEVNULL, timeout=240)


tool = lambda name: shutil.which(os.environ.get(name.upper(), name)) or os.environ.get(name.upper(), name)
for lang in sorted(p.name for p in here.iterdir() if p.is_dir()):
    if only and lang not in only:
        continue
    w = work / lang
    shutil.rmtree(w, ignore_errors=True)
    shutil.copytree(here / lang, w, ignore=shutil.ignore_patterns("*.log"))
    ROOTS[0] = (str(w), "/app")
    for src in sorted(w.iterdir()):
        name, out = src.stem, here / lang / (src.stem + ".log")
        try:
            if lang in ("node", "bun"):
                run([tool(lang), str(src)], w, out)
            elif lang == "deno":
                run([tool("deno"), "run", "--allow-all", str(src)], w, out)
            elif lang == "python":
                run([sys.executable, str(src)], w, out)
            elif lang == "ruby":
                run([tool("ruby"), str(src)], w, out)
            elif lang == "php":
                run([tool("php"), "-d", "display_errors=stderr", "-d", "html_errors=0", str(src)], w, out)
            elif lang == "elixir":
                run([tool("elixir"), str(src)], w, out)
            elif lang == "java":
                sh([tool("javac"), src.name], w)
                run([tool("java"), "-cp", ".", name], w, out)
            elif lang == "rust":
                sh([tool("rustc"), "-g", src.name], w)
                run([str(w / name)], w, out)
            elif lang == "go":
                (src / "go.mod").write_text("module example.com/%s\n\ngo 1.26\n" % name)
                sh([tool("go"), "build", "-o", "app.exe", "."], src)
                run([str(src / "app.exe")], src, out)
            elif lang == "dotnet":
                (src / (name + ".csproj")).write_text(CSPROJ)
                sh([tool("dotnet"), "build", "-v", "q", "-nologo", "-o", "out"], src)
                run([str(src / "out" / (name + ".exe"))], src, out)
        except Exception as e:
            print("FAILED", lang, src.name, e)
