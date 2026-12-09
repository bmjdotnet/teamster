package server

import (
	"context"
	"errors"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
	"github.com/bmjdotnet/teamster/internal/subscribe"
)

// modChannel adapts the subscription hub to the wake engine's ModChannel. The
// hub cannot be imported by the wake package (its dependencies reach back into
// it through config), so the translation of hub states and errors lives here.
type modChannel struct{ hub *subscribe.Hub }

func (m modChannel) Verify(ctx context.Context, session string, wait time.Duration) wake.ModState {
	switch m.hub.Verify(ctx, session, wait).State {
	case subscribe.Parked:
		return wake.ModParked
	case subscribe.Disconnected:
		return wake.ModDisconnected
	}
	return wake.ModAbsent
}

func (m modChannel) Deliver(ctx context.Context, session, agentID, text string) (string, error) {
	rc, err := m.hub.Deliver(ctx, subscribe.Target{SessionID: session, AgentID: agentID}, text)
	if err == nil {
		return rc.Detail, nil
	}
	return "", translateDeliverError(err)
}

// translateDeliverError maps the hub's failure causes onto the wake package's.
func translateDeliverError(err error) error {
	var nd *subscribe.NotDelivered
	if errors.Is(err, subscribe.ErrNotSubscribed) {
		return wake.ErrModNotSubscribed
	}
	if errors.Is(err, subscribe.ErrNotEntitled) {
		return wake.ErrModNotEntitled
	}
	// The hub reports every cause it knows on a failed Deliver, so translate
	// all of them: dropping all but the first would let a benign cause mask the
	// displacement alert.
	var causes []error
	for _, c := range []struct {
		hub  error
		wake error
	}{
		{subscribe.ErrAckUnattributable, wake.ErrModAckUnattributable},
		{subscribe.ErrUnexpectedDisplacement, wake.ErrModUnexpectedDisplacement},
		{subscribe.ErrAckStaleHandout, wake.ErrModAckStaleHandout},
		{subscribe.ErrSlotStaleGeneration, wake.ErrModSlotStaleGeneration},
	} {
		if errors.Is(err, c.hub) {
			causes = append(causes, c.wake)
		}
	}
	if len(causes) > 0 {
		return errors.Join(causes...)
	}
	if errors.As(err, &nd) {
		return &wake.ModNotDelivered{Reason: nd.Reason}
	}
	return err
}
