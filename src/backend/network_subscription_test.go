package magitrickle

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestNetworkSubscriptionReconnectsWithoutShuttingDown(t *testing.T) {
	var updates chan int
	var done chan struct{}
	attempts := 0
	s := &networkSubscription[int]{name: "test", subscribe: func() (chan int, chan struct{}, error) {
		attempts++
		if attempts == 1 {
			return nil, nil, errors.New("receive buffer unavailable")
		}
		updates, done = make(chan int, 1), make(chan struct{})
		return updates, done, nil
	}}
	defer s.close()
	if s.connect() || s.updates != nil || s.retry.ready == nil || s.retry.delay != time.Second {
		t.Fatal("initial failure did not schedule recovery")
	}
	s.retry.fired()
	if !s.connect() || s.retry.ready != nil {
		t.Fatal("reconnection failed")
	}
	oldDone := done
	close(updates)
	s.lost()
	select {
	case <-oldDone:
	default:
		t.Fatal("old subscription was not closed")
	}
	if s.updates != nil || s.retry.ready == nil || s.retry.delay != 2*time.Second {
		t.Fatal("closed channel would spin the event loop")
	}
	s.retry.fired()
	if !s.connect() || attempts != 3 {
		t.Fatal("lost subscription did not reconnect")
	}
	updates <- 42
	if <-s.updates != 42 {
		t.Fatal("new events not delivered")
	}
	close(updates)
}

func TestNetworkRetryBackoffAndReset(t *testing.T) {
	var retry networkRetry
	defer retry.clear()
	for _, expected := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		retry.fail()
		if retry.delay != expected*time.Second {
			t.Fatalf("delay=%s", retry.delay)
		}
		ready := retry.ready
		retry.fail()
		if retry.ready != ready || retry.delay != expected*time.Second {
			t.Fatal("new events postponed an already scheduled retry")
		}
		retry.fired()
	}
	retry.clear()
	retry.fail()
	if retry.delay != time.Second {
		t.Fatal("healthy recovery did not reset retry delay")
	}
}

func TestNetworkBatchDrainsOnlyAlreadyQueuedUpdates(t *testing.T) {
	ch := make(chan int, 4)
	ch <- 1
	ch <- 2
	s := networkSubscription[int]{updates: ch}
	var events []int
	s.drain(func(n int) {
		events = append(events, n)
		ch <- 3 // a continuous producer must not starve shutdown
	})
	if len(events) != 2 || events[0] != 1 || events[1] != 2 || len(ch) != 2 {
		t.Fatalf("batch=%v remaining=%d", events, len(ch))
	}
	close(ch)
	s.drain(func(int) {})
	if _, ok := <-s.updates; ok {
		t.Fatal("closed stream was not left for the reconnect handler")
	}
}

func TestNetworkChangesCoalesceLinkAndAddressStorm(t *testing.T) {
	changes := make(networkChanges)
	link := netlink.LinkUpdate{Link: &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 7, Flags: net.FlagUp}}}
	link.Header.Type = unix.RTM_NEWLINK
	for range 1000 {
		changes.link(link)
		changes.addr(netlink.AddrUpdate{NewAddr: true, LinkIndex: 7})
		changes.addr(netlink.AddrUpdate{NewAddr: true, LinkIndex: 9})
		changes.addr(netlink.AddrUpdate{NewAddr: false, LinkIndex: 3})
	}
	if len(changes) != 2 || !changes[7] || !changes[9] {
		t.Fatalf("changed interfaces: %v", changes)
	}
}
