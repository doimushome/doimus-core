package registry

import "fmt"

// GetDailyUsage returns commodity-aware daily totals for one device/month.
func (r *Registry) GetDailyUsage(deviceID, commodity, metric string, year, month int) ([]UsageDaily, error) {
	if err := r.StoreFor(deviceID); err != nil {
		return nil, err
	}
	return r.store.GetDailyUsage(deviceID, commodity, metric, year, month)
}

// GetMonthlyUsage returns commodity-aware monthly totals for one device.
func (r *Registry) GetMonthlyUsage(deviceID, commodity, metric string, limit int) ([]UsageMonthly, error) {
	if err := r.StoreFor(deviceID); err != nil {
		return nil, err
	}
	return r.store.GetMonthlyUsage(deviceID, commodity, metric, limit)
}

// ListUsagePeriods returns explicit bill/allocation periods for one device.
func (r *Registry) ListUsagePeriods(deviceID, commodity string, limit int) ([]UsagePeriod, error) {
	if err := r.StoreFor(deviceID); err != nil {
		return nil, err
	}
	return r.store.ListUsagePeriods(deviceID, commodity, limit)
}

// SaveUsagePeriod stores an explicit bill/allocation period for one device.
func (r *Registry) SaveUsagePeriod(period *UsagePeriod) error {
	if period == nil {
		return fmt.Errorf("usage period is required")
	}
	if err := r.StoreFor(period.DeviceID); err != nil {
		return err
	}
	return r.store.SaveUsagePeriod(period)
}
