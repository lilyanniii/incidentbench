"""Entry point: IncidentBench request JSON on stdin, diagnosis JSON on stdout."""

import json
import sys

from .agent import Agent


def main() -> None:
    req = json.load(sys.stdin)
    diagnosis = Agent(req).run()
    json.dump(diagnosis, sys.stdout)


if __name__ == "__main__":
    main()
