"""Run the agent server:  python -m sre_agent [config.yaml]   (or set $AGENT_CONFIG)."""

import logging
import sys

import uvicorn

from .config import load_config
from .server import create_app


def main() -> None:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    config = load_config(sys.argv[1] if len(sys.argv) > 1 else None)
    app = create_app(config)
    uvicorn.run(app, host=config.server.host, port=config.server.port)


if __name__ == "__main__":
    main()
