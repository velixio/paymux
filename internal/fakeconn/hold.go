package fakeconn

import (
	"context"

	"github.com/velixio/paymux/pkg/connector"
)

// HoldState is the scripted state of a connector registered with
// RegisterHold: the calls it received and what it answers.
type HoldState struct {
	// CaptureCalls and VoidCalls log every Capture and Void; SetHoldCalls logs
	// every SetHold.
	CaptureCalls, VoidCalls []connector.PaymentRef
	SetHoldCalls            []bool
	// CaptureErr and VoidErr fail the call; VoidStays makes Void answer the
	// payment still authorized, as a provider that confirms a void later does.
	CaptureErr, VoidErr error
	VoidStays           bool
	// CaptureStale makes Capture settle the payment but answer it as it was
	// (authorized), as a provider that captures asynchronously does.
	CaptureStale bool
	// CaptureLater makes Capture leave the payment authorized and answer it
	// so: the provider confirms the capture only later (a webhook, a fetch),
	// after the test settles the scripted payment.
	CaptureLater bool
	// Hold is what HoldState reports; HoldErr fails HoldState and SetHold.
	Hold    connector.HoldState
	HoldErr error
}

// RegisterHold is Register for a connector that implements
// connector.Capturer and connector.HoldManager. Capture settles the scripted
// payment as succeeded and Void as canceled, unless the HoldState says
// otherwise; the payment is found by provider_ref.
func RegisterHold(prefix string) *State {
	st := register(prefix, schema, connector.Info{}, true)
	return st
}

// Holds runs fn with the hold state locked.
func (s *State) Holds(fn func(h *HoldState)) { s.mu.Lock(); defer s.mu.Unlock(); fn(&s.hold) }

// HoldConn is the connector instance of RegisterHold.
type HoldConn struct{ *Conn }

func (c *HoldConn) settle(ref connector.PaymentRef, status connector.PaymentStatus) (connector.PaymentSnapshot, error) {
	snap, ok := c.st.Payments[ref.ProviderRef]
	if !ok {
		return connector.PaymentSnapshot{}, connector.ErrNotFound
	}
	snap.Status = status
	snap.RawStatus = string(status)
	c.st.Payments[ref.ProviderRef] = snap
	return snap, nil
}

// Capture implements connector.Capturer.
func (c *HoldConn) Capture(_ context.Context, ref connector.PaymentRef) (connector.PaymentSnapshot, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	c.st.hold.CaptureCalls = append(c.st.hold.CaptureCalls, ref)
	if c.st.hold.CaptureErr != nil {
		return connector.PaymentSnapshot{}, c.st.hold.CaptureErr
	}
	if c.st.hold.CaptureLater {
		snap, ok := c.st.Payments[ref.ProviderRef]
		if !ok {
			return connector.PaymentSnapshot{}, connector.ErrNotFound
		}
		return snap, nil
	}
	if c.st.hold.CaptureStale {
		before, ok := c.st.Payments[ref.ProviderRef]
		if _, err := c.settle(ref, connector.PaymentSucceeded); err != nil || !ok {
			return connector.PaymentSnapshot{}, connector.ErrNotFound
		}
		return before, nil
	}
	return c.settle(ref, connector.PaymentSucceeded)
}

// Void implements connector.Capturer.
func (c *HoldConn) Void(_ context.Context, ref connector.PaymentRef) (connector.PaymentSnapshot, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	c.st.hold.VoidCalls = append(c.st.hold.VoidCalls, ref)
	if c.st.hold.VoidErr != nil {
		return connector.PaymentSnapshot{}, c.st.hold.VoidErr
	}
	if c.st.hold.VoidStays {
		snap, ok := c.st.Payments[ref.ProviderRef]
		if !ok {
			return connector.PaymentSnapshot{}, connector.ErrNotFound
		}
		return snap, nil
	}
	return c.settle(ref, connector.PaymentCanceled)
}

// SetHold implements connector.HoldManager.
func (c *HoldConn) SetHold(_ context.Context, on bool) (connector.HoldState, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	c.st.hold.SetHoldCalls = append(c.st.hold.SetHoldCalls, on)
	if c.st.hold.HoldErr != nil {
		return connector.HoldState{}, c.st.hold.HoldErr
	}
	c.st.hold.Hold = connector.HoldState{On: on, Detail: "rule_1"}
	return c.st.hold.Hold, nil
}

// HoldState implements connector.HoldManager.
func (c *HoldConn) HoldState(context.Context) (connector.HoldState, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	return c.st.hold.Hold, c.st.hold.HoldErr
}
