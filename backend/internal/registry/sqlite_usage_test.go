package registry

import (
	"testing"
	"time"
)

func TestRecordUsageDelta_BaselineThenDailyAndMonthly(t *testing.T) {
	store := newTestStore(t)
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	counter := func(value float64) UsageCounter {
		return UsageCounter{
			DeviceID:  "water-main",
			Commodity: "water",
			Metric:    "volume",
			Value:     value,
		}
	}

	if err := store.RecordUsageDelta(counter(100), base); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	daily, err := store.GetDailyUsage("water-main", "water", "volume", 2027, 1)
	if err != nil {
		t.Fatalf("daily after baseline: %v", err)
	}
	if len(daily) != 0 {
		t.Fatalf("baseline must not create usage, got %d days", len(daily))
	}

	if err := store.RecordUsageDelta(counter(102.5), base.Add(24*time.Hour)); err != nil {
		t.Fatalf("delta: %v", err)
	}
	daily, err = store.GetDailyUsage("water-main", "water", "volume", 2027, 1)
	if err != nil {
		t.Fatalf("daily: %v", err)
	}
	if len(daily) != 1 || daily[0].Date != "2027-01-02" || daily[0].Value != 2.5 || daily[0].Unit != "m³" {
		t.Fatalf("unexpected daily rows: %#v", daily)
	}

	monthly, err := store.GetMonthlyUsage("water-main", "water", "volume", 12)
	if err != nil {
		t.Fatalf("monthly: %v", err)
	}
	if len(monthly) != 1 || monthly[0].Year != 2027 || monthly[0].Month != 1 || monthly[0].Value != 2.5 {
		t.Fatalf("unexpected monthly rows: %#v", monthly)
	}
}

func TestRecordUsageDelta_CommoditiesDoNotShareSeries(t *testing.T) {
	store := newTestStore(t)
	at := time.Date(2027, 2, 10, 9, 0, 0, 0, time.UTC)

	water := UsageCounter{DeviceID: "utility", Commodity: "water", Metric: "volume", Value: 10}
	gas := UsageCounter{DeviceID: "utility", Commodity: "gas", Metric: "volume", Value: 100}
	if err := store.RecordUsageDelta(water, at); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUsageDelta(gas, at); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUsageDelta(UsageCounter{DeviceID: "utility", Commodity: "water", Metric: "volume", Value: 14}, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUsageDelta(UsageCounter{DeviceID: "utility", Commodity: "gas", Metric: "volume", Value: 111}, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	waterDaily, _ := store.GetDailyUsage("utility", "water", "volume", 2027, 2)
	gasDaily, _ := store.GetDailyUsage("utility", "gas", "volume", 2027, 2)
	if len(waterDaily) != 1 || waterDaily[0].Value != 4 {
		t.Fatalf("water = %#v", waterDaily)
	}
	if len(gasDaily) != 1 || gasDaily[0].Value != 11 {
		t.Fatalf("gas = %#v", gasDaily)
	}
}

func TestRecordUsageDelta_ResetRequiresPersistentLowerReading(t *testing.T) {
	store := newTestStore(t)
	at := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	read := func(value float64, hour int) {
		t.Helper()
		err := store.RecordUsageDelta(UsageCounter{
			DeviceID: "gas", Commodity: "gas", Metric: "volume", Value: value,
		}, at.Add(time.Duration(hour)*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
	}

	read(100, 0)
	read(90, 1) // first drop is pending, no usage
	read(80, 2) // persistent drop resets baseline, no usage
	read(85, 3) // first post-reset delta

	monthly, err := store.GetMonthlyUsage("gas", "gas", "volume", 12)
	if err != nil {
		t.Fatal(err)
	}
	if len(monthly) != 1 || monthly[0].Value != 5 {
		t.Fatalf("expected only post-reset 5 m³, got %#v", monthly)
	}
}

func TestSaveAndListUsagePeriod_YearlySharedWater(t *testing.T) {
	store := newTestStore(t)
	cost := 184.32
	period := &UsagePeriod{
		DeviceID:  "shared-water",
		Commodity: "water",
		Metric:    "volume",
		StartDate: "2026-01-01",
		EndDate:   "2026-12-31",
		Usage:     123.4,
		Cost:      &cost,
		Currency:  "EUR",
		Source:    "yearly-bill",
		Label:     "Shared building water allocation",
	}

	if err := store.SaveUsagePeriod(period); err != nil {
		t.Fatalf("save: %v", err)
	}
	if period.ID == 0 {
		t.Fatal("expected period ID")
	}

	period.Usage = 130.1
	if err := store.SaveUsagePeriod(period); err != nil {
		t.Fatalf("update: %v", err)
	}

	periods, err := store.ListUsagePeriods("shared-water", "water", 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(periods) != 1 {
		t.Fatalf("expected one upserted period, got %d", len(periods))
	}
	got := periods[0]
	if got.Usage != 130.1 || got.Cost == nil || *got.Cost != 184.32 || got.Source != "yearly-bill" {
		t.Fatalf("unexpected period: %#v", got)
	}
	if got.Unit != "m³" {
		t.Fatalf("unit = %q, want m³", got.Unit)
	}
}
