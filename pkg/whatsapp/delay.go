package whatsapp

import (
	"context"
	"math"
	"math/rand"
	"sync"
	"time"

	"github.com/dimaskiddo/go-whatsapp-multidevice-rest/pkg/env"
	"go.mau.fi/whatsmeow/types"
)

// WhatsAppDelayConfig holds configuration for random delay behavior.
// Inspired by baileys-antiban's Gaussian jitter rate limiter.
type WhatsAppDelayConfig struct {
	// MinDelayMs is the minimum delay between messages in milliseconds.
	// Default: 1500ms
	MinDelayMs int64

	// MaxDelayMs is the maximum delay between messages in milliseconds.
	// Default: 5000ms
	MaxDelayMs int64

	// NewChatDelayMs is extra delay for first message to a new chat in milliseconds.
	// Default: 3000ms
	NewChatDelayMs int64

	// TypingDelayPerCharMs is typing simulation delay per character in milliseconds.
	// Default: 30ms per char
	TypingDelayPerCharMs int64

	// TypingDelayMaxMs caps the typing simulation delay in milliseconds.
	// Default: 3000ms
	TypingDelayMaxMs int64

	// BurstAllowance is the number of messages that can be sent faster before
	// full rate limiting kicks in.
	// Default: 3
	BurstAllowance int

	// BurstResetMs is the time in milliseconds after which the burst counter resets.
	// Default: 30000ms (30 seconds)
	BurstResetMs int64

	// Enabled controls whether delay is active.
	// Default: true
	Enabled bool
}

// DefaultDelayConfig returns the default delay configuration.
func DefaultDelayConfig() WhatsAppDelayConfig {
	return WhatsAppDelayConfig{
		MinDelayMs:          5000,
		MaxDelayMs:          15000,
		NewChatDelayMs:      3000,
		TypingDelayPerCharMs: 30,
		TypingDelayMaxMs:    3000,
		BurstAllowance:      3,
		BurstResetMs:        30000,
		Enabled:             true,
	}
}

// WhatsAppDelayTracker tracks per-client delay state.
type WhatsAppDelayTracker struct {
	config       WhatsAppDelayConfig
	knownChats   map[string]time.Time
	lastSendTime map[string]time.Time
	burstCount   map[string]int
	mu           sync.Mutex
}

var delayTrackers = make(map[string]*WhatsAppDelayTracker)
var delayTrackersMu sync.RWMutex

// GetDelayTracker returns the delay tracker for a given client JID,
// creating one if it doesn't exist.
func GetDelayTracker(jid string) *WhatsAppDelayTracker {
	delayTrackersMu.Lock()
	defer delayTrackersMu.Unlock()

	if tracker, ok := delayTrackers[jid]; ok {
		return tracker
	}

	config := DefaultDelayConfig()

	// Override from environment if set
	if v, err := env.GetEnvInt("WHATSAPP_DELAY_MIN_MS"); err == nil && v > 0 {
		config.MinDelayMs = int64(v)
	}
	if v, err := env.GetEnvInt("WHATSAPP_DELAY_MAX_MS"); err == nil && v > 0 {
		config.MaxDelayMs = int64(v)
	}
	if v, err := env.GetEnvInt("WHATSAPP_DELAY_NEW_CHAT_MS"); err == nil && v > 0 {
		config.NewChatDelayMs = int64(v)
	}
	if v, err := env.GetEnvInt("WHATSAPP_DELAY_TYPING_PER_CHAR_MS"); err == nil && v > 0 {
		config.TypingDelayPerCharMs = int64(v)
	}
	if v, err := env.GetEnvInt("WHATSAPP_DELAY_TYPING_MAX_MS"); err == nil && v > 0 {
		config.TypingDelayMaxMs = int64(v)
	}
	if v, err := env.GetEnvInt("WHATSAPP_DELAY_BURST_ALLOWANCE"); err == nil && v > 0 {
		config.BurstAllowance = v
	}
	if v, err := env.GetEnvInt("WHATSAPP_DELAY_BURST_RESET_MS"); err == nil && v > 0 {
		config.BurstResetMs = int64(v)
	}
	if v, err := env.GetEnvBool("WHATSAPP_DELAY_ENABLED"); err == nil {
		config.Enabled = v
	}

	tracker := &WhatsAppDelayTracker{
		config:       config,
		knownChats:   make(map[string]time.Time),
		lastSendTime: make(map[string]time.Time),
		burstCount:   make(map[string]int),
	}

	delayTrackers[jid] = tracker
	return tracker
}

// GaussianJitter generates a random delay using Box-Muller transform
// for a more human-like (Gaussian/normal) distribution.
// Values cluster around the middle of [min, max] instead of uniform spread.
func GaussianJitter(min, max int64) int64 {
	if min >= max {
		return min
	}

	// Box-Muller transform for normal distribution
	u1 := rand.Float64()
	u2 := rand.Float64()

	// Avoid log(0)
	for u1 == 0 {
		u1 = rand.Float64()
	}

	normal := math.Sqrt(-2*math.Log(u1)) * math.Cos(2*math.Pi*u2)

	// Map from ~N(0,1) to [0,1] range using sigmoid-like clamping
	// Most values will cluster around 0.5 (the middle)
	normalized := (normal + 3) / 6
	if normalized < 0 {
		normalized = 0
	}
	if normalized > 1 {
		normalized = 1
	}

	return min + int64(normalized*float64(max-min))
}

// CalculateDelay computes the delay before the next message can be sent.
// It returns the delay duration to wait.
func (t *WhatsAppDelayTracker) CalculateDelay(recipient string, content string) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.config.Enabled {
		return 0
	}

	now := time.Now()
	delay := int64(0)

	// Check burst allowance
	lastSend, hasLast := t.lastSendTime[recipient]
	if hasLast {
		elapsed := now.Sub(lastSend).Milliseconds()
		if elapsed > t.config.BurstResetMs {
			t.burstCount[recipient] = 0
		}
	}

	if t.burstCount[recipient] < t.config.BurstAllowance {
		t.burstCount[recipient]++
		// Faster during burst: 50%-100% of min delay
		delay = GaussianJitter(t.config.MinDelayMs/2, t.config.MinDelayMs)
	} else {
		// Normal rate: between min and max
		delay = GaussianJitter(t.config.MinDelayMs, t.config.MaxDelayMs)
	}

	// Extra delay for new chats (first message to this recipient)
	if _, known := t.knownChats[recipient]; !known {
		delay += GaussianJitter(t.config.NewChatDelayMs/2, t.config.NewChatDelayMs)
	}

	// Ensure minimum time since last message to same recipient
	if hasLast {
		timeSinceLast := now.Sub(lastSend).Milliseconds()
		if timeSinceLast < t.config.MinDelayMs {
			needed := t.config.MinDelayMs - timeSinceLast
			if needed > delay {
				delay = needed
			}
		}
	}

	// Typing simulation delay based on content length
	if len(content) > 0 {
		typingDelay := int64(len(content)) * t.config.TypingDelayPerCharMs
		if typingDelay > t.config.TypingDelayMaxMs {
			typingDelay = t.config.TypingDelayMaxMs
		}
		delay += GaussianJitter(typingDelay/2, typingDelay)
	}

	return time.Duration(delay) * time.Millisecond
}

// RecordSend records that a message was sent to the given recipient.
func (t *WhatsAppDelayTracker) RecordSend(recipient string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	t.lastSendTime[recipient] = now
	t.knownChats[recipient] = now
}

// WhatsAppRandomDelay is a convenience function that sleeps for a random
// human-like delay before sending a message. Returns immediately if delay is disabled.
func WhatsAppRandomDelay(jid string, recipient string, content string) {
	tracker := GetDelayTracker(jid)
	delay := tracker.CalculateDelay(recipient, content)
	if delay > 0 {
		time.Sleep(delay)
	}
}

// WhatsAppRecordSend records a send event for delay tracking.
func WhatsAppRecordSend(jid string, recipient string) {
	tracker := GetDelayTracker(jid)
	tracker.RecordSend(recipient)
}

// WhatsAppTypingDelay simulates realistic typing behavior:
// 1. Set presence available
// 2. Start composing (typing indicator shown)
// 3. Wait with occasional "paused" moments (like human pausing to think)
// 4. Resume composing
// 5. Clear composing status
//
// This should be called BEFORE sending the message.
func WhatsAppTypingDelay(jid string, rjid types.JID, content string) {
	tracker := GetDelayTracker(jid)
	if !tracker.config.Enabled {
		return
	}

	if WhatsAppClient[jid] == nil {
		return
	}

	totalDelay := tracker.CalculateDelay(rjid.String(), content)
	if totalDelay <= 0 {
		return
	}

	// Set online presence
	_ = WhatsAppClient[jid].SendPresence(context.Background(), types.PresenceAvailable)

	// Start composing
	_ = WhatsAppClient[jid].SendChatPresence(context.Background(), rjid, types.ChatPresenceComposing, types.ChatPresenceMediaText)

	remaining := totalDelay.Milliseconds()

	// Simulate typing with pauses (for longer delays)
	for remaining > 0 {
		// Type for 1-3 seconds, then pause briefly
		typeChunk := GaussianJitter(1000, 3000)
		if typeChunk > remaining {
			typeChunk = remaining
		}

		time.Sleep(time.Duration(typeChunk) * time.Millisecond)
		remaining -= typeChunk

		if remaining <= 0 {
			break
		}

		// Pause typing briefly (human-like "thinking" pause)
		if rand.Float64() < 0.3 { // 30% chance to pause
			_ = WhatsAppClient[jid].SendChatPresence(context.Background(), rjid, types.ChatPresencePaused, types.ChatPresenceMediaText)
			pauseDuration := GaussianJitter(500, 2000)
			if pauseDuration > remaining {
				pauseDuration = remaining
			}
			time.Sleep(time.Duration(pauseDuration) * time.Millisecond)
			remaining -= pauseDuration

			// Resume composing
			if remaining > 0 {
				_ = WhatsAppClient[jid].SendChatPresence(context.Background(), rjid, types.ChatPresenceComposing, types.ChatPresenceMediaText)
			}
		}
	}

	// Clear composing status
	_ = WhatsAppClient[jid].SendChatPresence(context.Background(), rjid, types.ChatPresencePaused, types.ChatPresenceMediaText)
}

// WhatsAppTypingDelayEnd clears presence after message is sent.
func WhatsAppTypingDelayEnd(jid string) {
	if WhatsAppClient[jid] == nil {
		return
	}
	_ = WhatsAppClient[jid].SendPresence(context.Background(), types.PresenceUnavailable)
}
