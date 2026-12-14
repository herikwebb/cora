"""Run the selected environment's pytest against the disposable checkout."""
import os
from pathlib import Path
import sys
import sysconfig
from types import ModuleType

source, *siblings = map(Path, sys.argv[1:])
del sys.argv[1:]
# Git can retain registrations for worktrees that no longer exist.
sources = [source.stat(), *(root.stat() for root in siblings if root.is_dir())]
snapshot = Path.cwd()
# The snapshot, the environment or both can be inside the checkout. A venv
# can even have the checkout itself as its prefix. Exempt just its libraries.
excluded = [snapshot.stat()]
for name in ("stdlib", "platstdlib", "purelib", "platlib"):
    library = Path(sysconfig.get_path(name))
    if library.is_dir():
        excluded.append(library.stat())


def checkout_path(path):
    # Match directory identities even on case-insensitive filesystems. Keep
    # the original suffix so the snapshot resolves its own directory links.
    for ancestor in (path, *path.parents):
        try:
            info = ancestor.stat()
        except (FileNotFoundError, NotADirectoryError):
            continue
        if any(os.path.samestat(info, other) for other in excluded):
            break
        if any(os.path.samestat(info, root) for root in sources):
            return path.relative_to(ancestor)
    return None


def source_path(entry):
    # A checkout symlink may point out, or an external alias may point in.
    path = Path(entry)
    relative = checkout_path(path)
    if relative is None:
        resolved = path.resolve()
        if resolved != path:
            relative = checkout_path(resolved)
    return relative


def redirect(entry):
    relative = source_path(entry)
    return entry if relative is None else str(snapshot / relative)


def module_paths(module):
    # Inspect stored metadata without running a lazy module or __getattr__.
    if not issubclass(type(module), ModuleType):
        return
    metadata = ModuleType.__getattribute__(module, "__dict__")
    filename = metadata.get("__file__")
    yield filename
    origin = getattr(metadata.get("__spec__"), "origin", None)
    if origin not in (filename, "built-in", "frozen"):
        yield origin
    yield from metadata.get("__path__") or ()


# Keep the same precedence as python -m pytest. An editable .pth entry
# must not jump ahead of the standard library or gain a checkout fallback.
sys.path[:] = [str(snapshot), *map(redirect, sys.path)]
import pytest

status = pytest.main()
if status == 0:
    # Import hooks can bypass sys.path, including for namespace packages.
    for module in list(sys.modules.values()):
        for entry in module_paths(module):
            if isinstance(entry, (str, os.PathLike)) and source_path(entry) is not None:
                sys.exit(f"pytest imported {entry} from the original checkout. "
                         "Use an environment without this editable install and "
                         "configure pytest's pythonpath relative to the project.")
sys.exit(status)
