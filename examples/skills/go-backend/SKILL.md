---
name: go-backend
description: Design, implement, and review Go backend code with attention to cancellation, errors, concurrency, and tests.
---

1. Read the module and package conventions before choosing an interface.
2. Keep storage and transport behind their existing boundaries. Pass context to work that can block.
3. Preserve useful error context and distinguish validation errors from infrastructure failures.
4. Test the affected packages. Exercise cancellation, concurrent access, and failed dependencies where relevant.
5. Report the exact checks run and any behavior left unverified.
