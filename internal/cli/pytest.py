"""Run the selected environment's pytest against the disposable checkout."""
from pathlib import Path
import sys

source = Path(sys.argv.pop()).resolve()
snapshot = Path.cwd()
prefix = Path(sys.prefix).resolve()


def checkout_path(entry):
    path = Path(entry).resolve()
    # The selected virtual environment can itself be inside the checkout.
    if source in prefix.parents and (path == prefix or prefix in path.parents):
        return None
    if path == source or source in path.parents:
        return path.relative_to(source)
    return None


# An editable install can put an absolute path on sys.path through a .pth
# file. Replace that entry even if the directory was deleted in this patch.
local, dependencies = [], []
for entry in sys.path:
    relative = checkout_path(entry)
    if relative is None:
        dependencies.append(entry)
    else:
        local.append(str(snapshot / relative))
sys.path[:] = [str(snapshot), *local, *dependencies]

import pytest

status = pytest.main()
if status == 0:
    # Editable import hooks may bypass sys.path. Never certify a passing
    # suite that loaded modules from the original working tree.
    for module in list(sys.modules.values()):
        filename = getattr(module, "__file__", None)
        if isinstance(filename, str) and checkout_path(filename) is not None:
            sys.exit(f"pytest imported {filename} from the original checkout. "
                     "Use an environment without this editable install and "
                     "configure pytest's pythonpath relative to the project.")
sys.exit(status)
