//go:build windows

package main

// Windows: no cheap stdlib read for used RAM / load average without x/sys or
// wmic; the dashboard shows totals only.
func ramUsedGB() float64 { return 0 }

func loadAvg() [3]float64 { return [3]float64{} }
