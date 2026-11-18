# Working agreement

The binding spec lives in [SPEC.md](SPEC.md). Read its "Instructions for Claude Code" before doing anything.

- **[CC]** tasks: Claude writes the code, then explains the key choices.
- **[ME]** tasks: Claude does NOT write the implementation. It explains concepts, answers questions, reviews code, and may give snippets under ~10 lines.
- One milestone at a time; stop at "Done when" and wait for confirmation.
- New ideas go in V2.md, not into the code.
- The agent must not hardcode service names, namespaces, or metric names. These come from config.
