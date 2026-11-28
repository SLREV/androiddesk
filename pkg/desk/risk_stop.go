package desk

import (
	"errors"
	"math"
)

// evaluatePaperStop calculates signals only; it does not submit transactions.
// All prices must be finite and strictly positive, and the caller must provide
// a fresh market quote rather than a previously cached price.
func evaluatePaperStop(entry, peak, current float64) (gainPct, floorPct, updatedPeak float64, triggered bool, err error) {
	for _, price := range []float64{entry, peak, current} {
		if price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
			return 0, 0, 0, false, errors.New("invalid position price")
		}
	}
	updatedPeak = math.Max(entry, math.Max(peak, current))
	gainPct = (current - entry) / entry * 100
	peakPct := (updatedPeak - entry) / entry * 100
	if math.IsNaN(gainPct) || math.IsInf(gainPct, 0) || math.IsNaN(peakPct) || math.IsInf(peakPct, 0) {
		return 0, 0, 0, false, errors.New("invalid position return")
	}
	floorPct = StopPct
	for _, level := range TrailLevels {
		if peakPct >= level.PeakPct {
			floorPct = level.FloorPct
			break
		}
	}
	return gainPct, floorPct, updatedPeak, gainPct <= floorPct, nil
}
