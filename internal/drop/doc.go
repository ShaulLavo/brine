// Package drop defines pure drop identities, lifecycle rules and bounded records.
// Parsed plans, manifests and receipts are data, never execution or serving
// authority. The control-store transaction must join current policy, requester,
// incarnation, lifetime, gateway revision and effect ownership before acting.
// Manifest lifetime excludes the authoritative last visit in that transaction.
package drop
