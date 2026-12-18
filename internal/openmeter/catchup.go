// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

// Contract catch-up lines.
//
// The provider used to charge the days between a contract's start and its
// subscription's as a pending line per recurring fee, a catch-up line. It
// no longer makes them, but invoices that already carry one are still
// written to Stripe, and the invoice writer folds each into its fee's own
// line.

// Metadata keys on a catch-up line.
const (
	// CatchUpMetadataKey is the ServicePricing whose fee the line catches
	// up.
	CatchUpMetadataKey = "datum_contract_catch_up"
	// CatchUpAmountMetadataKey is the line's amount before the fee's
	// discount. OpenMeter ignores a percentage discount on a manual line,
	// so the line's own amount is after it (ChargeDiscountMetadataKey has
	// the percentage), and the invoice writer puts it back.
	CatchUpAmountMetadataKey = "datum_amount_before_discount"
)
