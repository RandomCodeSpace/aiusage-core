package model

import (
	"slices"
	"strings"
)

// CostProvenance classifies who produced a cost figure.
type CostProvenance string

const (
	CostAbsent   CostProvenance = "none"
	CostVendor   CostProvenance = "vendor-reported"
	CostComputed CostProvenance = "computed"
)

var vendorPriceSources = []string{
	"copilot-nano-aiu",
	"crush-session-cost",
	"openclaw-reported",
	"pi-reported",
}

var vendorPriceSourceFamilies = []string{"goose"}

// VendorPriceSources returns a copy of exact adapter-stamped price sources.
func VendorPriceSources() []string { return slices.Clone(vendorPriceSources) }

// VendorPriceSourceFamilies returns a copy of adapter-stamped price-source prefixes.
func VendorPriceSourceFamilies() []string { return slices.Clone(vendorPriceSourceFamilies) }

// PriceProvenance classifies a stored price_source value.
func PriceProvenance(priceSource string) CostProvenance {
	if priceSource == "" {
		return CostAbsent
	}
	family, _, _ := strings.Cut(priceSource, "-")
	if slices.Contains(vendorPriceSources, priceSource) || slices.Contains(vendorPriceSourceFamilies, family) {
		return CostVendor
	}
	return CostComputed
}
