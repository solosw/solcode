// Package memory provides an embeddable, composable memory engine.
//
// Logical layers, ownership scopes, read/write plans, and persistence are
// independent concepts. Storage is supplied through interfaces; no particular
// backend is required. The engine does not create model clients or workers.
// Scope values must come from a trusted application boundary; they are not
// authentication credentials.
package memory
