"""Submit real file-reading chat tasks to a temporary native Light Agent."""

import argparse
import json
from pathlib import Path
import tempfile

from examples.support.light_agent import native_agent


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path, help="built native Light Agent CLI")
    parser.add_argument("--workspace", required=True, type=Path, help="workspace to read from")
    parser.add_argument("--file", required=True, help="relative path in the workspace")
    parser.add_argument("--model-config", type=Path, help="optional user-selected Light Agent model configuration")
    options = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="light-agent-native-demo-") as state:
        with native_agent(options.binary, options.workspace, state, options.model_config) as client:
            print(json.dumps(client.read_file(options.file), ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
