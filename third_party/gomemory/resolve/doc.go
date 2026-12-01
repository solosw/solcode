// Package resolve defines deduplication and conflict policy contracts.
// Resolvers propose version-checked changes independently of persistence; the
// host implements the policy. Inputs are read-only, results caller-owned, and
// implementations must support concurrent calls and propagate context errors.
package resolve
