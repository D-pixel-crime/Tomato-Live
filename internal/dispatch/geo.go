package dispatch

import "math"

const (
	earthRadiusKM = 6371.0
	degToRad      = math.Pi / 180.0
	radToDeg      = 180.0 / math.Pi
)

// GeoBox represents a latitude/longitude bounding box for SQL pre-filtering.
// When WrapsAntimeridian is true, valid longitudes satisfy (lng >= MinLng OR lng <= MaxLng).
type GeoBox struct {
	MinLat            float64
	MaxLat            float64
	MinLng            float64
	MaxLng            float64
	WrapsAntimeridian bool
}

// HaversineKM returns the great-circle distance in kilometers between two coordinates.
func HaversineKM(lat1, lng1, lat2, lng2 float64) float64 {
	dLat := (lat2 - lat1) * degToRad
	dLng := (lng2 - lng1) * degToRad
	sinLat := math.Sin(dLat / 2.0)
	sinLng := math.Sin(dLng / 2.0)
	a := sinLat*sinLat + math.Cos(lat1*degToRad)*math.Cos(lat2*degToRad)*sinLng*sinLng
	if a > 1.0 {
		a = 1.0
	} else if a < 0.0 {
		a = 0.0
	}
	return 2.0 * earthRadiusKM * math.Asin(math.Sqrt(a))
}

// BoundingBox computes a conservative latitude/longitude bounding box around (lat, lng)
// that contains every point within radiusKM.
func BoundingBox(lat, lng, radiusKM float64) GeoBox {
	if radiusKM <= 0 {
		return GeoBox{MinLat: lat, MaxLat: lat, MinLng: lng, MaxLng: lng}
	}

	deltaLat := (radiusKM / earthRadiusKM) * radToDeg
	minLat := math.Max(-90.0, lat-deltaLat)
	maxLat := math.Min(90.0, lat+deltaLat)

	// Near the poles, longitude lines converge sharply; use full longitude range.
	if minLat <= -89.9999 || maxLat >= 89.9999 {
		return GeoBox{
			MinLat: minLat,
			MaxLat: maxLat,
			MinLng: -180.0,
			MaxLng: 180.0,
		}
	}

	// Use the closer-to-pole latitude edge so the box is conservative across its height.
	maxAbsLat := math.Max(math.Abs(minLat), math.Abs(maxLat))
	cosLat := math.Cos(maxAbsLat * degToRad)
	if cosLat < 1e-6 {
		return GeoBox{
			MinLat: minLat,
			MaxLat: maxLat,
			MinLng: -180.0,
			MaxLng: 180.0,
		}
	}

	deltaLng := (radiusKM / (earthRadiusKM * cosLat)) * radToDeg
	if deltaLng >= 180.0 {
		return GeoBox{
			MinLat: minLat,
			MaxLat: maxLat,
			MinLng: -180.0,
			MaxLng: 180.0,
		}
	}

	minLng := lng - deltaLng
	maxLng := lng + deltaLng
	wraps := false

	if minLng < -180.0 {
		minLng += 360.0
		wraps = true
	}
	if maxLng > 180.0 {
		maxLng -= 360.0
		wraps = true
	}

	return GeoBox{
		MinLat:            minLat,
		MaxLat:            maxLat,
		MinLng:            minLng,
		MaxLng:            maxLng,
		WrapsAntimeridian: wraps,
	}
}
