import sys
from pathlib import Path

_ROOT = Path(__file__).resolve().parents[2]
for _p in (_ROOT, _ROOT / 'shared' / 'lib'):
    _s = str(_p)
    if _s not in sys.path:
        sys.path.insert(0, _s)