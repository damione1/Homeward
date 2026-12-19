package integrations_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"time"

	actions "github.com/damione1/Homeward/gen/home/actions/v1"
	"github.com/damione1/Homeward/internal/apitypes"
	"github.com/damione1/Homeward/internal/domain"
	"github.com/damione1/Homeward/internal/integrations"
	"github.com/damione1/Homeward/internal/storage"
	"google.golang.org/protobuf/proto"
)

// nha230AwaitTimerAt waits until a pending Next has armed a timer that fires
// no later than at, so the simulated clock is advanced against the rearmed wait.
func nha230AwaitTimerAt(t *testing.T, clock *nha025Clock, at time.Duration) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		clock.mu.Lock()
		for _, timer := range clock.timers {
			if !timer.stopped && timer.at <= at {
				clock.mu.Unlock()
				return
			}
		}
		clock.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("pending Next was not rearmed on the acknowledgement window")
}

func TestNHA230AcknowledgementWindowBounds(t *testing.T) {
	for _, invalid := range []time.Duration{0, time.Millisecond, 31 * time.Second} {
		if _, err := integrations.NewAcknowledgementWindow(invalid); !errors.Is(err, integrations.ErrInvalidInput) {
			t.Fatalf("window %v admitted", invalid)
		}
	}
	if err := (&integrations.Manager{}).SetAcknowledgementWindow(integrations.AcknowledgementWindow{}); !errors.Is(err, integrations.ErrInvalidInput) {
		t.Fatal("zero window admitted")
	}
}

func TestNHA230UnacknowledgedDispatchBecomesIndeterminateWithinWindow(t *testing.T) {
	driver := &nha025Driver{}
	rig := nha025Setup(t, driver, nil)
	clock := &nha025Clock{armed: make(chan struct{}, 16)}
	if err := rig.host.SetActionClock(clock); err != nil {
		t.Fatal(err)
	}
	window, err := integrations.NewAcknowledgementWindow(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.host.SetAcknowledgementWindow(window); err != nil {
		t.Fatal(err)
	}
	id := nha025ID(t, rig.request)
	var saved integrations.AdmittedCommand
	watched := make(chan integrations.ActionSnapshot, 4)
	watchErr := make(chan error, 1)
	// The watcher subscribes while the driver runs: its wait was armed on the
	// one-minute lease and must be rearmed when the driver returns.
	driver.call = func(_ context.Context, command integrations.AdmittedCommand) error {
		saved = command
		sub, err := rig.host.SubscribeAction(id)
		if err != nil {
			return err
		}
		initial, err := sub.Next(context.Background())
		if err != nil || initial.Status != actions.ActionStatus_ACTION_STATUS_DISPATCHED {
			sub.Close()
			return errors.New("driver did not observe its own dispatch")
		}
		go func() {
			defer sub.Close()
			for {
				got, err := sub.Next(context.Background())
				if err != nil {
					watchErr <- err
					return
				}
				watched <- got
			}
		}()
		return nil
	}
	response, err := rig.service.Dispatch(context.Background(), nha022Actor(t), rig.request)
	if err != nil || response.Status != actions.ActionStatus_ACTION_STATUS_DISPATCHED {
		t.Fatalf("dispatch=%v %v", response, err)
	}
	nha230AwaitTimerAt(t, clock, 2*time.Second)
	clock.Advance(2*time.Second - time.Millisecond)
	nha025Status(t, rig.host, id, actions.ActionStatus_ACTION_STATUS_DISPATCHED)
	select {
	case got := <-watched:
		t.Fatalf("terminal before the window: %+v", got)
	default:
	}
	clock.Advance(time.Millisecond)
	select {
	case got := <-watched:
		if got.Status != actions.ActionStatus_ACTION_STATUS_INDETERMINATE {
			t.Fatalf("window outcome = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("pending watch did not wake at the acknowledgement window")
	}
	if err := <-watchErr; !errors.Is(err, io.EOF) {
		t.Fatalf("terminal watch: %v", err)
	}
	nha025Status(t, rig.host, id, actions.ActionStatus_ACTION_STATUS_INDETERMINATE)
	if err := saved.Acknowledge(); !errors.Is(err, integrations.ErrActionTerminal) {
		t.Fatalf("late acknowledgement reopened the command: %v", err)
	}
	causality, err := saved.Causality()
	if err != nil {
		t.Fatal(err)
	}
	quality, _ := domain.NewQuality(domain.AvailabilityAvailable, domain.FreshnessFresh, domain.ProvenanceObserved)
	if err := nha025Publish(t, rig, true, &causality, quality); err != nil {
		t.Fatal(err)
	}
	nha025Status(t, rig.host, id, actions.ActionStatus_ACTION_STATUS_INDETERMINATE)
	if driver.Count() != 1 {
		t.Fatal("window repeated the physical command")
	}
}

func TestNHA230AcknowledgementWithinWindowKeepsTracking(t *testing.T) {
	for _, inside := range []bool{true, false} {
		name := "after-dispatch"
		if inside {
			name = "inside-dispatch"
		}
		t.Run(name, func(t *testing.T) {
			driver := &nha025Driver{}
			rig := nha025Setup(t, driver, nil)
			clock := &nha025Clock{}
			if err := rig.host.SetActionClock(clock); err != nil {
				t.Fatal(err)
			}
			window, _ := integrations.NewAcknowledgementWindow(2 * time.Second)
			if err := rig.host.SetAcknowledgementWindow(window); err != nil {
				t.Fatal(err)
			}
			var saved integrations.AdmittedCommand
			driver.call = func(_ context.Context, command integrations.AdmittedCommand) error {
				saved = command
				if inside {
					// A slow driver acknowledging from inside Dispatch is not cut
					// by the window, which arms only once Dispatch returns.
					clock.Advance(10 * time.Second)
					return command.Acknowledge()
				}
				return nil
			}
			if _, err := rig.service.Dispatch(context.Background(), nha022Actor(t), rig.request); err != nil {
				t.Fatal(err)
			}
			id := nha025ID(t, rig.request)
			if !inside {
				clock.Advance(time.Second)
				if err := saved.Acknowledge(); err != nil {
					t.Fatal(err)
				}
			}
			clock.Advance(5 * time.Second)
			nha025Status(t, rig.host, id, actions.ActionStatus_ACTION_STATUS_ACKNOWLEDGED)
			causality, err := saved.Causality()
			if err != nil {
				t.Fatal(err)
			}
			quality, _ := domain.NewQuality(domain.AvailabilityAvailable, domain.FreshnessFresh, domain.ProvenanceObserved)
			if err := nha025Publish(t, rig, true, &causality, quality); err != nil {
				t.Fatal(err)
			}
			nha025Status(t, rig.host, id, actions.ActionStatus_ACTION_STATUS_CONFIRMED)
		})
	}
}

func nha230Metadata(t *testing.T, request string, intention string) storage.CommandAPIMetadata {
	t.Helper()
	capability, _ := apitypes.ParseCapabilityName("homes/synthetic/entities/relay/capabilities/power")
	key, err := apitypes.ParseRequestID(request)
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := storage.NewCommandAPIMetadata(capability, &key, sha256.Sum256([]byte(intention)))
	if err != nil {
		t.Fatal(err)
	}
	return metadata
}

func nha230Terminal(t *testing.T, store *storage.Store, request *actions.CommandRequest) (*actions.CommandResponse, storage.IntentRecord) {
	t.Helper()
	id, _ := domain.ParseCommandID(request.CommandId)
	record, found, err := store.CommandIntent(context.Background(), id)
	if err != nil || !found {
		t.Fatal("intent missing", err)
	}
	terminal := &actions.CommandResponse{}
	if len(record.APITerminalResponse()) == 0 || proto.Unmarshal(record.APITerminalResponse(), terminal) != nil {
		t.Fatal("API terminal proof missing")
	}
	return terminal, record
}

func TestNHA230SilentDriverOperationEndsUnknownWithinWindow(t *testing.T) {
	store, _ := nha024Store(t)
	driver := &nha025Driver{}
	fixture := nha050Setup(t, driver)
	window, _ := integrations.NewAcknowledgementWindow(200 * time.Millisecond)
	if err := fixture.host.SetAcknowledgementWindow(window); err != nil {
		t.Fatal(err)
	}
	service, err := integrations.NewDurableCommandService(fixture.ctx, fixture.host, fixture.gen, store)
	if err != nil {
		t.Fatal(err)
	}
	continuation, cancelContinuation := context.WithCancel(fixture.ctx)
	defer func() {
		cancelContinuation()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = service.Close(ctx)
	}()
	request, err := fixture.prepared(t, service, "f230000000000000000000000000000a").Request()
	if err != nil {
		t.Fatal(err)
	}
	complete := make(chan struct{})
	started := time.Now()
	if _, err := service.Admit(fixture.ctx, continuation, fixture.actor, request, nha230Metadata(t, "42345678-1234-4123-8123-123456789abc", "silent power intention"), func() { close(complete) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-complete:
	case <-time.After(5 * time.Second):
		t.Fatal("silent command was not bounded")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("window did not bound the wait: %v", elapsed)
	}
	terminal, record := nha230Terminal(t, store, request)
	if terminal.Status != actions.ActionStatus_ACTION_STATUS_INDETERMINATE || record.ErrorKind() != storage.IntentNoError {
		t.Fatalf("silent outcome = %v kind %v, want unknown effect without failure", terminal, record.ErrorKind())
	}
	if driver.Count() != 1 {
		t.Fatal("window repeated the physical command")
	}
}

func TestNHA230ConcurrentCommandsOnOneEndpointAreDeferredNotFailed(t *testing.T) {
	store, _ := nha024Store(t)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	driver := &nha025Driver{call: func(ctx context.Context, command integrations.AdmittedCommand) error {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return command.Acknowledge()
	}}
	fixture := nha050Setup(t, driver)
	service, err := integrations.NewDurableCommandService(fixture.ctx, fixture.host, fixture.gen, store)
	if err != nil {
		t.Fatal(err)
	}
	confirmation, _ := integrations.NewConfirmationWindow(200 * time.Millisecond)
	if err := service.SetConfirmationWindow(confirmation); err != nil {
		t.Fatal(err)
	}
	continuation, cancelContinuation := context.WithCancel(fixture.ctx)
	defer func() {
		cancelContinuation()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = service.Close(ctx)
	}()
	first, err := fixture.prepared(t, service, "f230000000000000000000000000001a").Request()
	if err != nil {
		t.Fatal(err)
	}
	second, err := fixture.prepared(t, service, "f230000000000000000000000000002a").Request()
	if err != nil {
		t.Fatal(err)
	}
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	if _, err := service.Admit(fixture.ctx, continuation, fixture.actor, first, nha230Metadata(t, "52345678-1234-4123-8123-123456789abc", "first gesture"), func() { close(firstDone) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first command never reached its driver")
	}
	response, err := service.Admit(fixture.ctx, continuation, fixture.actor, second, nha230Metadata(t, "62345678-1234-4123-8123-123456789abc", "second gesture"), func() { close(secondDone) })
	if err != nil || response == nil || response.Status != actions.ActionStatus_ACTION_STATUS_ACCEPTED {
		t.Fatalf("second gesture not accepted: %v %v", response, err)
	}
	select {
	case <-secondDone:
		terminal, record := nha230Terminal(t, store, second)
		t.Fatalf("second gesture ended while the endpoint was busy: %v kind %v", terminal, record.ErrorKind())
	case <-entered:
		t.Fatal("second gesture entered the driver while the endpoint was busy")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	for _, done := range []chan struct{}{firstDone, secondDone} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("deferred gesture did not complete")
		}
	}
	for _, request := range []*actions.CommandRequest{first, second} {
		terminal, record := nha230Terminal(t, store, request)
		if terminal.Status != actions.ActionStatus_ACTION_STATUS_ACKNOWLEDGED || record.ErrorKind() != storage.IntentNoError {
			t.Fatalf("%s outcome = %v kind %v", request.CommandId, terminal, record.ErrorKind())
		}
	}
	if driver.Count() != 2 {
		t.Fatalf("driver calls = %d, want each gesture once", driver.Count())
	}
}
