package whatsapp

import (
	"math"
	"math/rand"
	"sync"
	"time"

	"github.com/dimaskiddo/go-whatsapp-multidevice-rest/pkg/env"
	"github.com/dimaskiddo/go-whatsapp-multidevice-rest/pkg/log"
)

var (
	globalDelayConfig DelayConfig
	delayMu           sync.Mutex

	// Per-activity counters:
	totalSendCount int
	burstCount     int
	lastSendTime   time.Time

	// Warm-up tracking:
	initTime time.Time

	// Per-contact risk tracking (simple LRU-like map):
	contactInfo = make(map[string]*contactState)

	// Rolling window for rate limiting:
	rollingWindow []time.Time
)

type DelayConfig struct {
	Enabled            bool
	MinDelayMs         int
	MaxDelayMs         int
	NewContactMinMs    int
	NewContactMaxMs    int
	BurstAllowance     int
	WarmupEnabled      bool
	WarmupDays         int
	MaxPerMinute       int
	MaxPerHour         int
	MaxPerDay          int
	GroupMultiplier    float64
	JitterStdDev       float64
}

type contactState struct {
	firstContact time.Time
	totalSent    int
	lastSent     time.Time
}

func init() {
	initTime = time.Now()

	loadDelayConfig()
}

func loadDelayConfig() {
	enabled, _ := env.GetEnvBool("DELAY_ENABLED")
	minMs, _ := env.GetEnvInt("DELAY_MIN_MS")
	maxMs, _ := env.GetEnvInt("DELAY_MAX_MS")
	newMinMs, _ := env.GetEnvInt("DELAY_NEW_CONTACT_MIN_MS")
	newMaxMs, _ := env.GetEnvInt("DELAY_NEW_CONTACT_MAX_MS")
	burst, _ := env.GetEnvInt("DELAY_BURST_ALLOWANCE")
	warmup, _ := env.GetEnvBool("DELAY_WARMUP_ENABLED")
	warmupDays, _ := env.GetEnvInt("DELAY_WARMUP_DAYS")
	maxMin, _ := env.GetEnvInt("DELAY_MAX_PER_MINUTE")
	maxHour, _ := env.GetEnvInt("DELAY_MAX_PER_HOUR")
	maxDay, _ := env.GetEnvInt("DELAY_MAX_PER_DAY")
	groupMultiplier, _ := env.GetEnvFloat64("DELAY_GROUP_MULTIPLIER")

	if minMs <= 0 {
		minMs = 1000
	}
	if maxMs <= 0 {
		maxMs = 4000
	}
	if newMinMs <= 0 {
		newMinMs = 2500
	}
	if newMaxMs <= 0 {
		newMaxMs = 6000
	}
	if burst <= 0 {
		burst = 5
	}
	if warmupDays <= 0 {
		warmupDays = 7
	}
	if maxMin <= 0 {
		maxMin = 20
	}
	if maxHour <= 0 {
		maxHour = 400
	}
	if maxDay <= 0 {
		maxDay = 2000
	}
	if groupMultiplier <= 0 {
		groupMultiplier = 0.8
	}

	globalDelayConfig = DelayConfig{
		Enabled:         enabled,
		MinDelayMs:      minMs,
		MaxDelayMs:      maxMs,
		NewContactMinMs: newMinMs,
		NewContactMaxMs: newMaxMs,
		BurstAllowance:  burst,
		WarmupEnabled:   warmup,
		WarmupDays:      warmupDays,
		MaxPerMinute:    maxMin,
		MaxPerHour:      maxHour,
		MaxPerDay:       maxDay,
		GroupMultiplier: groupMultiplier,
	}
}

func gaussianRandom(mean, stdDev float64) float64 {
	return rand.NormFloat64()*stdDev + mean
}

func clamp(val, min, max float64) float64 {
	if val < min {
		return min
	}
	if val > max {
		return max
	}
	return val
}

func warmupMultiplier(elapsed time.Duration, warmupDays int) float64 {
	hours := elapsed.Hours()
	totalHours := float64(warmupDays) * 24.0

	if hours >= totalHours {
		return 1.0
	}

	// S-curve (sigmoid-like) growth: slow start, accelerate, then plateau
	ratio := hours / totalHours
	return 0.15 + 0.85*(1.0/(1.0+math.Exp(-10.0*(ratio-0.5))))
}

func getContactRiskMultiplier(rjid string) float64 {
	state, ok := contactInfo[rjid]
	if !ok {
		// Unknown contact: highest risk (longest delay)
		return 2.5
	}

	hoursSinceLast := time.Since(state.lastSent).Hours()
	totalSent := state.totalSent

	if totalSent <= 2 {
		return 2.0
	}

	if hoursSinceLast > 48 {
		return 2.0
	}

	if hoursSinceLast > 24 {
		return 1.5
	}

	if totalSent < 10 {
		return 1.3
	}

	return 1.0
}

func isGroupJID(rjid string) bool {
	// Same logic as WhatsAppComposeJID: check for '-' or length >=18
	id := rjid
	for i := 0; i < len(id); i++ {
		if id[i] == '@' {
			id = id[:i]
			break
		}
	}
	return len(id) >= 18 || (len(id) > 0 && id[0] == '-')
}

func trackContact(rjid string) {
	state, ok := contactInfo[rjid]
	if !ok {
		contactInfo[rjid] = &contactState{
			firstContact: time.Now(),
			totalSent:    1,
			lastSent:     time.Now(),
		}
		return
	}
	state.totalSent++
	state.lastSent = time.Now()
}

func trackSend() {
	delayMu.Lock()
	defer delayMu.Unlock()

	totalSendCount++
	burstCount++

	now := time.Now()
	if now.Sub(lastSendTime) > 5*time.Second {
		burstCount = 0
	}
	lastSendTime = now

	// Rolling window cleanup
	cutoff := now.Add(-1 * time.Minute)
	var filtered []time.Time
	for _, t := range rollingWindow {
		if t.After(cutoff) {
			filtered = append(filtered, t)
		}
	}
	rollingWindow = append(filtered, now)
}

func checkRateLimits() bool {
	now := time.Now()

	// Per minute check
	minCutoff := now.Add(-1 * time.Minute)
	minCount := 0
	for _, t := range rollingWindow {
		if t.After(minCutoff) {
			minCount++
		}
	}
	if minCount >= globalDelayConfig.MaxPerMinute {
		return false
	}

	// Per day check
	dayCutoff := now.Add(-24 * time.Hour)
	dayCount := 0
	for _, t := range rollingWindow {
		if t.After(dayCutoff) {
			dayCount++
		}
	}
	if dayCount >= globalDelayConfig.MaxPerDay {
		return false
	}

	return true
}

// DelayBeforeSend blocks for a computed random delay and returns false if rate-limited.
func DelayBeforeSend(jid, rjid string) bool {
	if !globalDelayConfig.Enabled {
		return true
	}

	delayMu.Lock()

	// Rate limit check
	if !checkRateLimits() {
		delayMu.Unlock()
		log.Print(nil).Warnf("[%s] Rate limit exceeded, pausing before send to %s", maskJID(jid), maskJID(rjid))
		time.Sleep(10 * time.Second)
		return true
	}

	// Warmup multiplier
	warmupMul := 1.0
	if globalDelayConfig.WarmupEnabled {
		warmupMul = warmupMultiplier(time.Since(initTime), globalDelayConfig.WarmupDays)
	}

	// Contact risk multiplier
	riskMul := getContactRiskMultiplier(rjid)

	// Group multiplier
	gMul := 1.0
	if isGroupJID(rjid) {
		gMul = globalDelayConfig.GroupMultiplier
	}

	// Base delay with Gaussian jitter
	mean := float64(globalDelayConfig.MinDelayMs+globalDelayConfig.MaxDelayMs) / 2.0
	stdDev := (float64(globalDelayConfig.MaxDelayMs) - float64(globalDelayConfig.MinDelayMs)) / 6.0
	baseDelay := gaussianRandom(mean, stdDev)
	baseDelay = clamp(baseDelay, float64(globalDelayConfig.MinDelayMs), float64(globalDelayConfig.MaxDelayMs))

	// For new contacts, use a higher delay range
	if riskMul >= 2.0 {
		newMean := float64(globalDelayConfig.NewContactMinMs+globalDelayConfig.NewContactMaxMs) / 2.0
		newStdDev := (float64(globalDelayConfig.NewContactMaxMs) - float64(globalDelayConfig.NewContactMinMs)) / 6.0
		baseDelay = gaussianRandom(newMean, newStdDev)
		baseDelay = clamp(baseDelay, float64(globalDelayConfig.NewContactMinMs), float64(globalDelayConfig.NewContactMaxMs))
	}

	// Burst allowance: if burst count is low, reduce delay
	burstMul := 1.0
	if burstCount < globalDelayConfig.BurstAllowance {
		burstMul = 0.3
	}

	// Compose final delay
	finalDelay := baseDelay * warmupMul * riskMul * gMul * burstMul

	// Ensure minimum delay
	if finalDelay < 200 {
		finalDelay = 200
	}

	duration := time.Duration(finalDelay) * time.Millisecond

	// Track the send before unlocking
	trackContact(rjid)
	now := time.Now()
	totalSendCount++
	burstCount++
	if now.Sub(lastSendTime) > 5*time.Second {
		burstCount = 0
	}
	lastSendTime = now

	cutoff := now.Add(-1 * time.Minute)
	var filtered []time.Time
	for _, t := range rollingWindow {
		if t.After(cutoff) {
			filtered = append(filtered, t)
		}
	}
	rollingWindow = append(filtered, now)

	delayMu.Unlock()

	// Actually sleep for the computed delay
	if duration > 0 {
		log.Print(nil).Debugf("[%s] Delay before send to %s: %.0fms (warmup:%.2f, risk:%.2f, group:%.2f, burst:%.2f)",
			maskJID(jid), maskJID(rjid), duration.Seconds()*1000, warmupMul, riskMul, gMul, burstMul)
		time.Sleep(duration)
	}

	return true
}

func ReloadDelayConfig() {
	delayMu.Lock()
	defer delayMu.Unlock()

	loadDelayConfig()
}
