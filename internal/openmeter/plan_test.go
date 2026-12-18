// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"testing"

	om "github.com/openmeterio/openmeter/api/client/go"
	omv3 "github.com/openmeterio/openmeter/api/v3"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
)

func TestPlanFeatureIDs(t *testing.T) {
	flat := omv3.BillingRateCard{Key: "fee", Name: "fee"}
	plan := planFixture("p", "p", usageRateCard("rc", "usage_feature"), flat, usageRateCard("rc2", "other"))

	got := PlanFeatureIDs(plan)
	if len(got) != 2 || got[0] != "feat-usage_feature" || got[1] != "feat-other" {
		t.Fatalf("PlanFeatureIDs = %v, want [feat-usage_feature feat-other]", got)
	}
}

// TestNewUsageRateCard reads what pricing needs from a usage rate card: the
// meter and filters, the price, the unit conversion and the discount.
func TestNewUsageRateCard(t *testing.T) {
	region := "us-east"
	memory := usageRateCard("memory", "memory")
	memory.UnitConfig = &omv3.BillingUnitConfig{Operation: omv3.BillingUnitConfigOperationDivide, ConversionFactor: "1073741824"}
	discount := float32(30)
	memory.Discounts = &omv3.BillingRateCardDiscounts{Percentage: &discount}

	mem, err := NewUsageRateCard(memory, "memory_seconds", map[string]om.FilterString{"region": {Eq: &region}})
	if err != nil {
		t.Fatalf("NewUsageRateCard: %v", err)
	}
	if mem.MeterSlug != "memory_seconds" || mem.Filters["region"].Eq == nil || *mem.Filters["region"].Eq != region {
		t.Errorf("memory card meter/filters = %q %+v", mem.MeterSlug, mem.Filters)
	}
	if mem.Price == nil || mem.Price.Type() != productcatalog.UnitPriceType {
		t.Errorf("memory card price = %+v, want unit", mem.Price)
	}
	if mem.UnitConfig == nil || mem.UnitConfig.ConversionFactor.String() != "1073741824" {
		t.Errorf("memory card unit config = %+v", mem.UnitConfig)
	}
	if mem.Discounts == nil || mem.Discounts.Percentage == nil || mem.Discounts.Percentage.Percentage.String() != "30%" {
		t.Errorf("memory card discounts = %+v, want 30%%", mem.Discounts)
	}

	plain, err := NewUsageRateCard(usageRateCard("old", "old"), "old_meter", nil)
	if err != nil {
		t.Fatalf("NewUsageRateCard: %v", err)
	}
	if plain.Discounts != nil {
		t.Errorf("card without a discount has discounts = %+v", plain.Discounts)
	}
}
