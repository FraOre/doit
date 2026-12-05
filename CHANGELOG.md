# Changelog

All notable changes to this project will be documented here.

The project intends to follow Semantic Versioning.

## [0.1.0] - 2026-12-06

### Added

- Deterministic plan-driven execution with private Git checkpoints, bounded
  developer concurrency, review, verification and conservative recovery.
- Native OpenCode and Codex CLI adapters with capability checks, structured
  review handoffs, managed process cleanup and role-scoped usage accounting.
- Usage limits, foreground run controls, normalized logs and inference-free
  status and report commands.
- Initial project documentation.
- Functional requirements for the MVP.
- Initial architecture and development roadmap.
- Engineering guidelines for coding agents.
- Architecture decisions for native CLI orchestration.
- Architecture decisions for bounded review cycles.
- Bootstrap CLI with stable `help` and `version` output.
- Credential-free CI for formatting, vet, tests and build.
- Internal single-process runner with group cleanup evidence.
- Private Git checkpoint primitives: isolated store, candidate sealing and compare-and-swap publication.
- Local run state primitives: advisory writer lock, versioned snapshots with intent and reservations, atomic durable writes and immutable result records.
- Harden run state durability tracking, paid reservation atomicity and operation evidence matching.
- Harden run directory creation durability, operation identity binding and sequence reuse rejection.
- Harden concurrent root initialization, cleanup reconciliation, result-to-intent binding and publication finalization.
- Normalize irrelevant Codex block_reason text on non-blocked review verdicts
  to preserve valid Sol correction handoffs.
- Add installation, usage, benchmark and release instructions plus a
  credential-free cross-platform build matrix.
