#!/usr/bin/env python3
"""Compatibility entry point for examples.native.origin."""

from pathlib import Path
import sys

if not __package__:
    sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from examples.native.origin import main


if __name__ == "__main__":
    raise SystemExit(main())
