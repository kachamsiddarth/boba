---
name: code-review
description: Review code changes and pull requests for correctness, regressions, permission issues, concurrency, and missing tests.
---

1. Identify the behavior the change is meant to deliver and follow the affected code paths.
2. Check how malformed input, cancellation, retries, and partial failures propagate.
3. Prioritize actionable findings. Give a source location, a concrete trigger, and the impact.
4. Separate verified findings from open questions and describe the tests you ran.
