// OSS-build fallback for the Circuit Breaker registration. The page imports
// this module through @enterprise; the injected twsl implementation replaces
// it and registers the Circuit Breaker store at module load.
export {};
