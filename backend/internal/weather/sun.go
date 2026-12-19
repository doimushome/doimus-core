package weather

import (
	"math"
	"time"
)

// SunPosition holds the calculated sun position.
type SunPosition struct {
	Altitude  float64 // degrees above horizon
	Azimuth   float64 // degrees from north (0=North, 90=East, 180=South, 270=West)
	IsDaytime bool
}

// degToRad converts degrees to radians.
func degToRad(d float64) float64 { return d * math.Pi / 180.0 }

// radToDeg converts radians to degrees.
func radToDeg(r float64) float64 { return r * 180.0 / math.Pi }

// CalcSunPosition calculates the sun's altitude and azimuth for a given time and location.
func CalcSunPosition(t time.Time, lat, lon float64) SunPosition {
	// Based on the NOAA Solar Calculator algorithms
	// Uses the PSA (Platforma Solar de Almería) algorithm which is accurate enough for home automation

	n := julianDay(t)

	// Mean solar noon
	longitudeHour := lon / 15.0

	// Solar mean anomaly
	M := (357.5291 + 0.98560028*(n-2451545.0))
	M = math.Mod(M, 360.0)
	if M < 0 {
		M += 360.0
	}

	// Equation of center
	C := 1.9148*math.Sin(degToRad(M)) + 0.0200*math.Sin(degToRad(2*M)) + 0.0003*math.Sin(degToRad(3*M))

	// Ecliptic longitude
	lambda := math.Mod(M+C+180.0+102.9372, 360.0)
	if lambda < 0 {
		lambda += 360.0
	}

	// Declination of the Sun
	sinLambda := math.Sin(degToRad(lambda))
	declination := math.Asin(sinLambda * math.Sin(degToRad(23.44)))

	// Equation of time (minutes)
	eot := 229.18 * (0.000075 + 0.001868*math.Cos(degToRad(M)) - 0.032077*math.Sin(degToRad(M)) - 0.014615*math.Cos(degToRad(2*M)) - 0.04089*math.Sin(degToRad(2*M)))

	// Time correction (minutes); 0 is the timezone offset from UTC, since we work in UTC.
	timeCorrection := eot + 4.0*longitudeHour

	// Local solar time
	utcHour := float64(t.UTC().Hour()) + float64(t.UTC().Minute())/60.0
	localSolarTime := math.Mod(utcHour*60.0+timeCorrection, 1440.0)
	if localSolarTime < 0 {
		localSolarTime += 1440.0
	}

	// Hour angle
	hourAngle := localSolarTime/4.0 - 180.0
	if hourAngle < -180 {
		hourAngle += 360
	}
	if hourAngle > 180 {
		hourAngle -= 360
	}

	// Solar elevation
	latRad := degToRad(lat)
	decRad := declination
	haRad := degToRad(hourAngle)

	elevation := math.Asin(math.Sin(latRad)*math.Sin(decRad) + math.Cos(latRad)*math.Cos(decRad)*math.Cos(haRad))
	altitude := radToDeg(elevation)

	// Solar azimuth — atan2(−sin(H), tan(δ)·cos(φ) − sin(φ)·cos(H)) gives azimuth from north directly.
	// No +180° conversion needed (that's for the sin(H), cos(H)·sin(φ) − tan(δ)·cos(φ) variant).
	azRad := math.Atan2(-math.Sin(haRad), math.Tan(decRad)*math.Cos(latRad)-math.Sin(latRad)*math.Cos(haRad))
	azimuth := radToDeg(azRad)
	if azimuth < 0 {
		azimuth += 360.0
	}

	return SunPosition{
		Altitude:  altitude,
		Azimuth:   azimuth,
		IsDaytime: altitude > 0,
	}
}

// julianDay calculates the Julian Day number for a given time.
func julianDay(t time.Time) float64 {
	// Use UTC for calculations
	t = t.UTC()
	y := float64(t.Year())
	m := float64(t.Month())
	d := float64(t.Day()) + float64(t.Hour())/24.0 + float64(t.Minute())/1440.0 + float64(t.Second())/86400.0

	if m <= 2 {
		y--
		m += 12
	}

	a := math.Floor(y / 100.0)
	b := 2.0 - a + math.Floor(a/4.0)

	return math.Floor(365.25*(y+4716.0)) + math.Floor(30.6001*(m+1.0)) + d + b - 1524.5
}
