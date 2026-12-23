# Hello egress

A Kild component in Python. `main.py` is all of it: what it is (`info`), its settings (`instance_schema`), and the calls Kild makes (`Paths`).

```sh
uv sync                                        # or: python -m venv .venv && .venv/bin/pip install -e .
kild conformance uv run main.py                # starts it like Kild does and runs every check of its kind
sh pack.sh                                     # writes a .kpkg with everything in it
kild components packages add hello-egress-0.1.0.kpkg
```

`uv run main.py` alone only says that Kild starts it.

What an error means: https://github.com/lu2000luk/kild/blob/master/site/src/content/docs/guides/write-a-component.mdx#troubleshooting

- When you change the version, change it in `main.py`, `manifest.yaml` and `pyproject.toml`.
- The package holds one file for every system, so libraries with compiled parts cannot go into it. `pack.sh` tells you when one is there.
- A server loads a package without a signature only with `component.packages.allow_unsigned` on. `kild components pack --help` says how to sign one.
- The API: https://github.com/lu2000luk/kild/tree/master/sdk/python
