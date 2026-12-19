package weather

// WMOCategory maps WMO weather condition codes (from OpenWeatherMap) to categories.
type ConditionCategory int

const (
	Clear         ConditionCategory = 0
	FewClouds     ConditionCategory = 1
	BrokenClouds  ConditionCategory = 2
	Overcast      ConditionCategory = 3
	Fog           ConditionCategory = 4
	Drizzle       ConditionCategory = 5
	Rain          ConditionCategory = 6
	Hail          ConditionCategory = 7
	Snow          ConditionCategory = 8
	Severe        ConditionCategory = 9
)

func WMOCategory(code int) ConditionCategory {
	switch {
	case code >= 200 && code < 300:
		if code == 202 || code == 212 || code == 221 || code == 232 {
			return Severe
		}
		return Rain
	case code >= 300 && code < 400:
		return Drizzle
	case code >= 500 && code < 600:
		if code == 504 || code == 531 {
			return Severe
		}
		return Rain
	case code >= 600 && code < 700:
		if code == 511 {
			return Hail
		}
		return Snow
	case code >= 700 && code < 800:
		return Fog
	case code == 800:
		return Clear
	case code == 801:
		return FewClouds
	case code == 802 || code == 803:
		return BrokenClouds
	case code == 804:
		return Overcast
	default:
		return Clear
	}
}

func IsRaining(c ConditionCategory) bool {
	return c == Rain || c == Severe || c == Drizzle
}

func IsSnowing(c ConditionCategory) bool {
	return c == Snow || c == Hail
}
