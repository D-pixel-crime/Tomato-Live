package dispatch

import (
	"math"
	"testing"
)

func TestHaversineKM(t *testing.T) {
	t.Run("same point is zero", func(t *testing.T) {
		if d := HaversineKM(26.2183, 78.1828, 26.2183, 78.1828); d != 0 {
			t.Fatalf("expected 0, got %f", d)
		}
	})

	t.Run("one degree latitude is about 111.2 km", func(t *testing.T) {
		d := HaversineKM(0, 0, 1, 0)
		if math.Abs(d-111.195) > 0.2 {
			t.Fatalf("expected ~111.195 km, got %f", d)
		}
	})

	t.Run("antipodal points do not produce NaN", func(t *testing.T) {
		d := HaversineKM(0, 0, 0, 180)
		if math.IsNaN(d) || math.IsInf(d, 0) {
			t.Fatalf("invalid antipodal distance: %f", d)
		}
		if math.Abs(d-math.Pi*earthRadiusKM) > 1.0 {
			t.Fatalf("unexpected antipodal distance: %f", d)
		}
	})

	t.Run("ordering matches proximity", func(t *testing.T) {
		originLat, originLng := 26.2183, 78.1828
		near := HaversineKM(originLat, originLng, 26.2200, 78.1840)
		far := HaversineKM(originLat, originLng, 26.2400, 78.2000)
		if !(near < far) {
			t.Fatalf("expected near (%f) < far (%f)", near, far)
		}
	})
}

func TestBoundingBox(t *testing.T) {
	t.Run("normal box contains points within radius", func(t *testing.T) {
		centerLat, centerLng, radiusKM := 26.2183, 78.1828, 10.0
		box := BoundingBox(centerLat, centerLng, radiusKM)
		if box.WrapsAntimeridian {
			t.Fatalf("expected non-wrapping box")
		}
		if !(box.MinLat < centerLat && centerLat < box.MaxLat) {
			t.Fatalf("invalid lat bounds: %+v", box)
		}
		if !(box.MinLng < centerLng && centerLng < box.MaxLng) {
			t.Fatalf("invalid lng bounds: %+v", box)
		}
		// 5 km north/east should lie inside the box
		pLat, pLng := 26.25, 78.22
		if HaversineKM(centerLat, centerLng, pLat, pLng) <= radiusKM {
			if pLat < box.MinLat || pLat > box.MaxLat || pLng < box.MinLng || pLng > box.MaxLng {
				t.Fatalf("point inside radius fell outside box: (%f,%f) box=%+v", pLat, pLng, box)
			}
		}
	})

	t.Run("antimeridian wrap", func(t *testing.T) {
		box := BoundingBox(0, 179.98, 10.0)
		if !box.WrapsAntimeridian {
			t.Fatalf("expected WrapsAntimeridian=true, got %+v", box)
		}
		if box.MinLng <= 0 || box.MaxLng >= 0 {
			t.Fatalf("expected wrapped longitude range [>0 .. 180] U [-180 .. <0], got %+v", box)
		}
	})

	t.Run("near pole uses full longitude range", func(t *testing.T) {
		box := BoundingBox(89.99, 10.0, 20.0)
		if box.MinLng != -180.0 || box.MaxLng != 180.0 || box.WrapsAntimeridian {
			t.Fatalf("expected full longitude span near pole, got %+v", box)
		}
		if box.MaxLat != 90.0 {
			t.Fatalf("expected max lat clamped to 90, got %f", box.MaxLat)
		}
	})
}
