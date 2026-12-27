package store

import (
	"strings"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// Build the predicate from the same vocabulary as model.PriceProvenance.
func vendorPriceSourceSQL(srcCol string) string {
	exact := model.VendorPriceSources()
	quoted := make([]string, len(exact))
	for i, v := range exact {
		quoted[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	parts := make([]string, 0, len(model.VendorPriceSourceFamilies())+1)
	if len(quoted) > 0 {
		parts = append(parts, srcCol+" IN ("+strings.Join(quoted, ",")+")")
	}
	for _, f := range model.VendorPriceSourceFamilies() {
		esc := strings.ReplaceAll(f, "'", "''")
		parts = append(parts, "("+srcCol+" = '"+esc+"' OR "+srcCol+" LIKE '"+esc+"-%')")
	}
	if len(parts) == 0 {
		return "0"
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

func computedCostCountSQL(costCol, srcCol string) string {
	return `COALESCE(SUM(CASE WHEN ` + costCol + ` IS NOT NULL AND NOT ` +
		vendorPriceSourceSQL(srcCol) + ` THEN 1 ELSE 0 END),0)`
}
