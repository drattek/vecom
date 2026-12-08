package sync

import mysqlInfra "core-orchestrator/internal/infrastructure/mysql"

// physicalStock es la existencia total, sin restar nada.
func physicalStock(stocks []mysqlInfra.ProductStockDTO) int {
	total := 0
	for _, stock := range stocks {
		total += stock.AvailableQty
	}
	return total
}
