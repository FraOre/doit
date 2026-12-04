# Changelog

All notable changes to this project will be documented here.

The project intends to follow Semantic Versioning.

## Unreleased

### Added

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