# lakeview-export

The command-line tool that downloads a Lakeview export. `README.md` covers how to build and run it.

## Weigh a guard before you build it

**Weigh a guard before you build it.** When a PR adds or tightens something that can refuse, stop, lock out, delete, charge or page (a check, limit, lock, revoke, deletion, drain or alert), end its Merge Danger section with three lines:
- **Case:** how often the guarded case happens in normal use, with the evidence: a log, an incident, a test of a real caller's path, or the dependency's documented behaviour.
- **Wrong fire:** whom it refuses, stops, deletes, charges or pages when it fires wrongly, and how often.
- **Way out:** what the customer sees, and who lifts it with which screen or command.

If the wrong fire is likelier or worse than the case, do not build the guard. A guard against a credible case for private media, money, data or playback still ships, and the three lines make it precise. A PR without such a guard writes none of this.

Fail closed is decided case by case by the owner, in `phoenix-lakeview/decisions/`. Do not extend it to another case by analogy. Where no decision covers a case, weigh it with the three lines.
