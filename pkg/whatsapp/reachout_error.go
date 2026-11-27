package whatsapp

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/dimaskiddo/go-whatsapp-multidevice-rest/pkg/log"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// reachoutSubscribeTimeout bounds the pre-warm SubscribePresence so an
// unhealthy socket cannot stall the retry.
const reachoutSubscribeTimeout = 3 * time.Second

// ErrReachoutTimelock is a sentinel error for WhatsApp server error 463
// (NackCallerReachoutTimelocked). This is WhatsApp's server-side anti-spam
// restriction on starting new chats. It cannot be bypassed by the client.
var ErrReachoutTimelock = errors.New("WhatsApp rejected this send (error 463). This usually means the recipient is a cold contact (no prior conversation), the WhatsApp account is restricted to mobile-only by Meta, or privacy tokens are missing/expired. Try messaging this number from the official WhatsApp app once, ask the recipient to message you first, or wait a few minutes before retrying. An automatic pre-warm + retry has already been attempted by the server.")

// IsReachoutTimelockError reports whether err is WhatsApp server error 463
// (NackCallerReachoutTimelocked / "reach-out timelock").
//
// whatsmeow formats this error as: fmt.Errorf("%w %d", ErrServerReturnedError, code)
// which produces "server returned error 463".
func IsReachoutTimelockError(err error) bool {
	return err != nil &&
		errors.Is(err, whatsmeow.ErrServerReturnedError) &&
		strings.HasSuffix(err.Error(), " 463")
}

// isUserJID reports whether the JID is a 1:1 user JID (regular or hidden/LID).
// Error 463 does not apply to group/broadcast/newsletter/legacy-server JIDs.
func isUserJID(jid types.JID) bool {
	return jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer
}

// SendMessageWithReachoutRetry sends msg to recipient and, if the send fails
// with WhatsApp error 463 on a 1:1 user JID, performs a SubscribePresence
// pre-warm and retries the send exactly once.
//
// SubscribePresence is the only step in WA-Web's chat-open sequence that
// participates in whatsmeow's privacy-token path (it attaches any cached
// tctoken to the subscribe stanza). The retry itself does the real work:
// whatsmeow's post-send issuePrivacyTokenAndSave runs on the failed first
// attempt and lets the second succeed once a token is in place.
//
// Group/broadcast/newsletter/legacy-server JIDs skip the retry — 463 does
// not apply to them.
func SendMessageWithReachoutRetry(ctx context.Context, client *whatsmeow.Client, recipient types.JID, msg *waE2E.Message) (whatsmeow.SendResponse, error) {
	resp, err := client.SendMessage(ctx, recipient, msg)
	if err == nil || !IsReachoutTimelockError(err) || !isUserJID(recipient) {
		return resp, err
	}

	log.Print(nil).Warnf("Send to %s rejected with WhatsApp error 463; subscribing to presence and retrying once", recipient.String())

	// Detached context so an upstream cancel cannot abort the subscribe mid-flight
	warmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reachoutSubscribeTimeout)
	if subscribeErr := client.SubscribePresence(warmCtx, recipient); subscribeErr != nil {
		log.Print(nil).Debugf("Pre-warm SubscribePresence for %s failed: %v", recipient.String(), subscribeErr)
	}
	cancel()

	resp, err = client.SendMessage(ctx, recipient, msg)
	if err != nil {
		log.Print(nil).Warnf("Retry send to %s after pre-warm still failed: %v", recipient.String(), err)
	} else {
		log.Print(nil).Infof("Retry send to %s after pre-warm succeeded", recipient.String())
	}
	return resp, err
}

// NormalizeSendError maps known WhatsApp server errors to friendlier messages.
// Returns ErrReachoutTimelock for error 463, or the original error otherwise.
func NormalizeSendError(err error) error {
	if IsReachoutTimelockError(err) {
		return ErrReachoutTimelock
	}
	return err
}
