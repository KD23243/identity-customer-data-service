/*
 * Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
 *
 * Choreo Labs licenses this file to you under the Apache License,
 * Version 2.0 (the "License"); you may not use this file except
 * in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

package activemq

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	profileModel "github.com/wso2/identity-customer-data-service/internal/profile/model"
	"github.com/wso2/identity-customer-data-service/internal/system/config"
)

var profileIDInBody = regexp.MustCompile(`"profile_id":"([^"]+)"`)

// pausingBroker is a fake STOMP broker that stops reading a connection for a while after the
// first SEND, as ActiveMQ does under producer flow control. It records the profile ID of each
// SEND that it reads, and counts the connections that it accepts.
type pausingBroker struct {
	listener net.Listener
	pause    time.Duration

	mu       sync.Mutex
	conns    []net.Conn
	received map[string]bool
	paused   bool
}

func startPausingBroker(t *testing.T, pause time.Duration) *pausingBroker {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	b := &pausingBroker{listener: listener, pause: pause, received: map[string]bool{}}
	t.Cleanup(func() {
		_ = listener.Close()
		b.mu.Lock()
		for _, c := range b.conns {
			_ = c.Close()
		}
		b.mu.Unlock()
	})

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			b.mu.Lock()
			b.conns = append(b.conns, conn)
			b.mu.Unlock()
			go b.serve(conn)
		}
	}()
	return b
}

func (b *pausingBroker) addr() string {
	return "tcp://" + b.listener.Addr().String()
}

func (b *pausingBroker) serve(conn net.Conn) {
	reader := bufio.NewReader(conn)
	for {
		raw, err := readFrame(reader)
		if err != nil {
			return
		}
		command, headers := parseFrame(raw)
		switch command {
		case frameConnect, frameStomp:
			_, _ = conn.Write([]byte("CONNECTED\nversion:1.2\n\n\x00"))
		case "SEND":
			_, body, _ := strings.Cut(raw, "\n\n")
			b.mu.Lock()
			if m := profileIDInBody.FindStringSubmatch(body); m != nil {
				b.received[m[1]] = true
			}
			pauseNow := !b.paused
			b.paused = true
			b.mu.Unlock()
			if pauseNow {
				time.Sleep(b.pause)
			}
		case frameDisconnect:
			_, _ = conn.Write([]byte("RECEIPT\nreceipt-id:" + headers["receipt"] + "\n\n\x00"))
		}
	}
}

func (b *pausingBroker) state() (received map[string]bool, connections int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	received = make(map[string]bool, len(b.received))
	for id := range b.received {
		received[id] = true
	}
	return received, len(b.conns)
}

// Test_ProfileQueue_keepsAcceptedSendsWhenTheBrokerPushesBack covers a broker that stops reading
// for longer than the send timeout. go-stomp queues a frame before it writes it, so a send that
// returned nil can still wait in its queue. The sends that time out return an error, the
// connection is kept, and every profile for which Enqueue returned nil reaches the broker.
func Test_ProfileQueue_keepsAcceptedSendsWhenTheBrokerPushesBack(t *testing.T) {
	previous := sendTimeout
	sendTimeout = time.Second
	t.Cleanup(func() { sendTimeout = previous })

	broker := startPausingBroker(t, 6*time.Second)
	q, err := NewProfileQueue(broker.addr(), "", "", "/queue/profiles", config.TLSConfig{})
	if err != nil {
		t.Fatalf("failed to connect to the fake broker: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = q.Close(ctx)
	})

	// 16 MB in all is more than the socket buffers of both sides hold, also where they grow to
	// several MB, so the broker pushes back during the pause.
	padding := strings.Repeat("x", 256<<10)
	var mu sync.Mutex
	accepted, failed := map[string]bool{}, 0
	var wg sync.WaitGroup
	for p := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 16 {
				id := fmt.Sprintf("p%d-%d", p, i)
				err := q.Enqueue(profileModel.Profile{ProfileID: id, Traits: map[string]any{"padding": padding}})
				mu.Lock()
				if err == nil {
					accepted[id] = true
				} else {
					failed++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	// Wait while the broker still reads the queued sends. A lost send never arrives, so the wait
	// ends when no send arrived for a while.
	var lost []string
	connections := 0
	limit := time.Now().Add(60 * time.Second)
	lastCount, lastProgress := -1, time.Now()
	for {
		var received map[string]bool
		received, connections = broker.state()
		lost = lost[:0]
		for id := range accepted {
			if !received[id] {
				lost = append(lost, id)
			}
		}
		if len(received) != lastCount {
			lastCount, lastProgress = len(received), time.Now()
		}
		if len(lost) == 0 || time.Since(lastProgress) > 5*time.Second || time.Now().After(limit) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if failed == 0 && connections == 1 {
		t.Fatal("no send timed out and the producer did not reconnect, so the broker did not push back")
	}
	if len(lost) > 0 {
		t.Errorf("Enqueue returned nil for %d of %d profiles that the broker never received: %v",
			len(lost), len(accepted), lost)
	}
	if connections != 1 {
		t.Errorf("the producer opened %d connections, want 1: a send timeout must not replace the connection",
			connections)
	}
}
