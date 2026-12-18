// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

// ChargeMetadataKey is on a line that came from a billing Charge, which
// staff added before charges were removed. Nothing makes these lines any
// more; the invoice writer holds one it can't build.
const ChargeMetadataKey = "datum_charge"

// ChargeDiscountMetadataKey is the percentage off a pending line the
// provider added, for the invoice writer.
const ChargeDiscountMetadataKey = "datum_discount_percent"

// NontaxableTaxCode is Stripe's tax code for a line that's never taxed.
const NontaxableTaxCode = "txcd_00000000"
