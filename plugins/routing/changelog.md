- fix: fallbacks for direct key and OAuth requests follow the virtual key's access under a wildcard
  <Warning>
  The `routing.Governance` interface gains `ResolveFallbackAccess`. Out-of-tree implementations must add it.
  </Warning>
- chore: upgraded core to v1.22.0 and framework to v1.19.0
