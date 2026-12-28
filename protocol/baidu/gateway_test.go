package baidu

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
)

type gatewayTestDialer struct {
	dial func(context.Context) (net.Conn, error)
}

func (d gatewayTestDialer) DialContext(ctx context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	return d.dial(ctx)
}

func (gatewayTestDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("unexpected packet connection")
}

func TestGatewayCooldownDistinguishesCallerCancellation(t *testing.T) {
	for _, test := range []struct {
		name           string
		parentTimeout  time.Duration
		gatewayTimeout time.Duration
		cancelParent   bool
		dialError      error
		wantError      error
		wantCooldown   bool
	}{
		{name: "caller cancellation", gatewayTimeout: time.Second, cancelParent: true, wantError: context.Canceled},
		{name: "caller deadline", parentTimeout: 30 * time.Millisecond, gatewayTimeout: time.Second, wantError: context.DeadlineExceeded},
		{name: "gateway timeout", gatewayTimeout: 30 * time.Millisecond, wantError: context.DeadlineExceeded, wantCooldown: true},
		{name: "gateway refusal", gatewayTimeout: time.Second, dialError: errors.New("connection refused"), wantCooldown: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := context.Background()
			var cancel context.CancelFunc
			if test.parentTimeout > 0 {
				parent, cancel = context.WithTimeout(parent, test.parentTimeout)
			} else {
				parent, cancel = context.WithCancel(parent)
			}
			defer cancel()
			started := make(chan struct{})
			now := time.Unix(1234, 0)
			out := &Outbound{
				timeout:  test.gatewayTimeout,
				now:      func() time.Time { return now },
				gateways: []gateway{{address: M.ParseSocksaddr("127.0.0.1:443")}},
				dialer: gatewayTestDialer{dial: func(ctx context.Context) (net.Conn, error) {
					close(started)
					if test.dialError != nil {
						return nil, test.dialError
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}},
			}
			result := make(chan error, 1)
			go func() {
				_, _, err := out.dialGateway(parent)
				result <- err
			}()
			<-started
			if test.cancelParent {
				cancel()
			}
			err := <-result
			if test.wantError != nil && !errors.Is(err, test.wantError) {
				t.Fatalf("error = %v, want %v", err, test.wantError)
			}
			if test.dialError != nil && !errors.Is(err, test.dialError) {
				t.Fatalf("error = %v, want dial error %v", err, test.dialError)
			}
			if test.wantCooldown && !out.gateways[0].failedAt.Equal(now) {
				t.Fatalf("gateway failure time = %v, want %v", out.gateways[0].failedAt, now)
			}
			if !test.wantCooldown && !out.gateways[0].failedAt.IsZero() {
				t.Fatalf("caller cancellation cooled healthy gateway at %v", out.gateways[0].failedAt)
			}
		})
	}
}
