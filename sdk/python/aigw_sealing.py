# SPDX-License-Identifier: Apache-2.0
"""The old place of ``kinherd.sealing``, for programs that load this file by its path. Needs src/ next to it."""

import os
import sys

_src = os.path.join(os.path.dirname(os.path.abspath(__file__)), "src")
sys.path.insert(0, _src)
try:
    from kinherd import sealing as _sealing
finally:
    sys.path.remove(_src)

globals().update({k: v for k, v in vars(_sealing).items() if not k.startswith("__")})
