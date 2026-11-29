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

// Package activemq provides the queues backed by an ActiveMQ broker over STOMP. It registers itself as
// the activemq provider of the queue package.
package activemq

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-stomp/stomp/v3"
	"github.com/go-stomp/stomp/v3/frame"

	profileModel "github.com/wso2/identity-customer-data-service/internal/profile/model"
	schemaModel "github.com/wso2/identity-customer-data-service/internal/profile_schema/model"
	"github.com/wso2/identity-customer-data-service/internal/system/config"
	"github.com/wso2/identity-customer-data-service/internal/system/log"
	"github.com/wso2/identity-customer-data-service/internal/system/queue"
	"github.com/wso2/identity-customer-data-service/internal/system/utils"
)

const (
	contentTypeJSON = "application/json"
	// prefetchHeader limits how many unacknowledged messages ActiveMQ sends one subscription.
	prefetchHeader    = "activemq.prefetchSize"
	initialBackoff    = 2 * time.Second
	maxBackoff        = 60 * time.Second
	backoffMultiplier = 2
)

var (
	// sendTimeout is the time that a send waits for the I/O loop of go-stomp to
	// take the frame.
	sendTimeout = stomp.DefaultMsgSendTimeout
	// retireTimeout is the time that a replaced connection gets for a graceful
	// disconnect before its socket is closed by force.
	retireTimeout = 5 * time.Second
	// connectTimeout bounds the STOMP handshake of a new connection. Without it,
	// a broker that accepts the socket but never answers CONNECT holds the dial
	// for good.
	connectTimeout = 10 * time.Second
)

func init() {
	queue.RegisterProfileQueueProvider(queue.TypeActiveMQ,
		func(cfg config.ExternalBrokerConfig, tlsCfg config.TLSConfig) (queue.ProfileUnificationQueue, error) {
			return NewProfileQueue(cfg.Addr, cfg.Username, cfg.Password, cfg.ProfileQueueName, tlsCfg)
		},
	)
	queue.RegisterSchemaSyncQueueProvider(queue.TypeActiveMQ,
		func(cfg config.ExternalBrokerConfig, tlsCfg config.TLSConfig) (queue.SchemaSyncQueue, error) {
			return NewSchemaSyncQueue(cfg.Addr, cfg.Username, cfg.Password, cfg.SchemaSyncQueueName, tlsCfg)
		},
	)
}

// managedConn holds a STOMP connection and re-dials transparently when the
// connection is lost. The conn field is protected by mu to prevent data races
// between concurrent Enqueue calls, consumer goroutines, and reconnect
// attempts. The generation is incremented every time a new connection is
// installed so consumers can detect whether a closed subscription belongs to
// an intentionally retired connection or to the current live connection.
// The done channel is used to signal consumer goroutines to exit during
// graceful shutdown. The netConn field holds the socket of the current
// connection, so that a close which does not finish inside its deadline can be
// ended by force.
type managedConn struct {
	addr     string
	username string
	password string
	tlsCfg   config.TLSConfig

	mu          sync.RWMutex
	conn        *stomp.Conn
	netConn     net.Conn
	generation  uint64
	reconnectMu sync.Mutex
	done        chan struct{}
	doneOnce    sync.Once
	// closed guards the install in dial against a concurrent shutdown. It is
	// read and written under mu, which is also the lock that installs a
	// connection, so a connection is never installed after shutdown.
	closed bool

	// closeOnce disconnects once and keeps the result, so a repeated Close
	// returns the same answer.
	closeOnce sync.Once
	closeErr  error

	// retiring holds the connections that a reconnect replaced and that are
	// still being closed, keyed by a channel that is closed when they are. It is
	// read and written under mu, so that a close also ends them in its deadline.
	retiring map[chan struct{}]net.Conn
}

func newManagedConn(addr, username, password string, tlsCfg config.TLSConfig) (*managedConn, error) {
	mc := &managedConn{
		addr:     addr,
		username: username,
		password: password,
		tlsCfg:   tlsCfg,
		done:     make(chan struct{}),
	}
	if err := mc.dial(); err != nil {
		return nil, err
	}
	return mc, nil
}

// parseAddr strips a transport scheme from addr and returns the bare
// "host:port" and whether TLS should be used.
//
// Supported schemes:
//   - "ssl://"  → TLS (ActiveMQ SSL transport)
//   - "tcp://"  → plain TCP
//   - no scheme → plain TCP (bare "host:port")
func parseAddr(addr string) (hostPort string, useTLS bool) {
	switch {
	case strings.HasPrefix(addr, "ssl://"):
		return strings.TrimPrefix(addr, "ssl://"), true
	case strings.HasPrefix(addr, "tcp://"):
		return strings.TrimPrefix(addr, "tcp://"), false
	}
	return addr, false
}

func (mc *managedConn) dial() error {
	hostPort, useTLS := parseAddr(mc.addr)

	opts := []func(*stomp.Conn) error{
		stomp.ConnOpt.Login(mc.username, mc.password),
		// Disable STOMP-level heartbeats to avoid spurious read-timeout
		// disconnects when the broker sends heartbeats less frequently than
		// the negotiated interval. TCP keepalive (set below) provides
		// equivalent liveness detection for half-open connections.
		stomp.ConnOpt.HeartBeat(0, 0),
		stomp.ConnOpt.MsgSendTimeout(sendTimeout),
	}

	// Use a dialer with an explicit connect timeout and TCP keepalive.
	// The timeout prevents indefinite blocking during reconnects. Keepalive
	// lets the OS probe idle connections and surface half-open or
	// load-balancer-dropped sockets without relying on STOMP heartbeats.
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	var netConn net.Conn
	var err error
	if useTLS {
		// Build CA pool from system roots, then append the trust store if
		// configured — same pattern as identity_client.go. This allows the
		// broker's internal CA cert to be added to the existing trust_store
		// without any new config fields.
		rootCAs, sysErr := x509.SystemCertPool()
		if sysErr != nil || rootCAs == nil {
			rootCAs = x509.NewCertPool()
		}
		if mc.tlsCfg.TrustStore != "" {
			certDir := mc.tlsCfg.CertDir
			if certDir == "" {
				certDir = filepath.Join(utils.GetCDSHome(), "etc", "certs")
			}
			if !filepath.IsAbs(certDir) {
				if abs, absErr := filepath.Abs(certDir); absErr == nil {
					certDir = abs
				}
			}
			trustPEM, readErr := os.ReadFile(filepath.Clean(filepath.Join(certDir, mc.tlsCfg.TrustStore)))
			if readErr != nil {
				return fmt.Errorf("activemq: failed to read trust_store: %w", readErr)
			}
			if ok := rootCAs.AppendCertsFromPEM(trustPEM); !ok {
				return fmt.Errorf("activemq: failed to append certs from trust_store")
			}
		}
		netConn, err = tls.DialWithDialer(dialer, "tcp", hostPort, &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    rootCAs,
		})
	} else {
		netConn, err = dialer.Dial("tcp", hostPort)
	}
	if err != nil {
		return fmt.Errorf("activemq: dial %s: %w", mc.addr, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	stompConn, err := stomp.ConnectWithContext(ctx, netConn, opts...)
	cancel()
	if err != nil {
		_ = netConn.Close() // prevent fd leak if STOMP handshake fails
		return fmt.Errorf("activemq: dial %s: %w", mc.addr, err)
	}

	mc.mu.Lock()
	if mc.closed {
		mc.mu.Unlock()
		_ = netConn.Close()
		return fmt.Errorf("activemq: the connection to %s was not installed because the queue is closed", mc.addr)
	}
	oldConn, oldNetConn := mc.conn, mc.netConn
	mc.conn = stompConn
	mc.netConn = netConn
	mc.generation++
	var retired chan struct{}
	if oldConn != nil {
		retired = make(chan struct{})
		if mc.retiring == nil {
			mc.retiring = map[chan struct{}]net.Conn{}
		}
		mc.retiring[retired] = oldNetConn
	}
	mc.mu.Unlock()

	if oldConn != nil {
		go func() {
			retire(oldConn, oldNetConn, retireTimeout)
			mc.mu.Lock()
			delete(mc.retiring, retired)
			mc.mu.Unlock()
			close(retired)
		}()
	}
	return nil
}

// retire ends a connection that a reconnect replaced. It asks for a graceful
// disconnect, but closes the socket by force when the disconnect does not
// finish inside timeout. The I/O loop of a stalled connection never answers,
// and the socket must close so that the broker drops the consumer of the
// connection and gives its unacknowledged messages to another consumer.
func retire(conn *stomp.Conn, netConn net.Conn, timeout time.Duration) {
	disconnected := make(chan struct{})
	go func() {
		_ = conn.Disconnect()
		close(disconnected)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-disconnected:
	case <-timer.C:
	}

	if netConn != nil {
		_ = netConn.Close()
	}
}

// getConn returns the current connection under a read lock.
func (mc *managedConn) getConn() *stomp.Conn {
	mc.mu.RLock()
	defer mc.mu.RUnlock()
	return mc.conn
}

// send publishes one message on the current connection. Every message carries
// the persistent header: ActiveMQ treats a STOMP message without it as
// non-persistent and keeps it only in memory, so a broker restart or failover
// would discard every job still in the queue.
func (mc *managedConn) send(destination string, data []byte) error {
	return mc.getConn().Send(destination, contentTypeJSON, data,
		stomp.SendOpt.Header("persistent", "true"))
}

// getConnAndGeneration returns the current connection and its generation under
// a read lock. Consumers use this to detect whether a closed subscription came
// from a stale, intentionally retired connection.
func (mc *managedConn) getConnAndGeneration() (*stomp.Conn, uint64) {
	mc.mu.RLock()
	defer mc.mu.RUnlock()
	return mc.conn, mc.generation
}

// shutdown signals all consumer goroutines to stop. Safe to call more than
// once.
func (mc *managedConn) shutdown() {
	mc.mu.Lock()
	mc.closed = true
	mc.mu.Unlock()

	mc.doneOnce.Do(func() { close(mc.done) })
}

// isShuttingDown returns true after shutdown has been called.
func (mc *managedConn) isShuttingDown() bool {
	select {
	case <-mc.done:
		return true
	default:
		return false
	}
}

// closeWithin stops the consumer goroutines and disconnects from the broker
// inside ctx. It is safe to call more than once.
func (mc *managedConn) closeWithin(ctx context.Context) error {
	mc.closeOnce.Do(func() { mc.closeErr = mc.disconnectWithin(ctx) })
	return mc.closeErr
}

// disconnectWithin ends the current connection inside ctx. go-stomp waits
// longer for a disconnect receipt than the whole shutdown deadline, so the
// socket is closed by force when ctx expires first.
//
// The connection itself is kept, so a late Enqueue reports a send error.
func (mc *managedConn) disconnectWithin(ctx context.Context) error {
	mc.shutdown()

	mc.mu.RLock()
	conn, netConn := mc.conn, mc.netConn
	retiring := make(map[chan struct{}]net.Conn, len(mc.retiring))
	for retired, oldNetConn := range mc.retiring {
		retiring[retired] = oldNetConn
	}
	mc.mu.RUnlock()

	err := disconnectCurrent(ctx, conn, netConn)

	// The connections that a reconnect replaced end in the same deadline, so
	// that no socket stays open after the close returns.
	for retired, oldNetConn := range retiring {
		select {
		case <-retired:
		case <-ctx.Done():
			if oldNetConn != nil {
				_ = oldNetConn.Close()
			}
			<-retired
		}
	}

	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("activemq: the shutdown deadline passed, so the connection to %s was closed by force: %w",
			mc.addr, err)
	}
	return err
}

// disconnectCurrent disconnects the installed connection inside ctx, and closes
// its socket by force when ctx expires first. It then returns the error of ctx.
func disconnectCurrent(ctx context.Context, conn *stomp.Conn, netConn net.Conn) error {
	if conn == nil {
		return nil
	}

	result := make(chan error, 1)
	go func() { result <- conn.Disconnect() }()

	select {
	case err := <-result:
		return err
	case <-ctx.Done():
	}

	if netConn != nil {
		_ = netConn.Close()
	}
	<-result
	return ctx.Err()
}

// reconnectWithBackoff attempts to re-establish the connection, retrying up
// to maxAttempts times with exponential backoff capped at maxBackoff. Pass 0
// for unlimited retries (used by long-lived consumers). Returns an error if
// all attempts are exhausted or if shutdown is signaled.
func (mc *managedConn) reconnectWithBackoff(context string, maxAttempts int) error {
	mc.reconnectMu.Lock()
	defer mc.reconnectMu.Unlock()

	logger := log.GetLogger()
	backoff := initialBackoff
	attempt := 0

	for {
		if mc.isShuttingDown() {
			return fmt.Errorf("activemq: reconnect aborted, shutting down (%s)", context)
		}

		attempt++
		if maxAttempts > 0 && attempt > maxAttempts {
			return fmt.Errorf("activemq: exhausted %d reconnect attempts (%s)", maxAttempts, context)
		}

		logger.Error(fmt.Sprintf(
			"activemq: connection lost (%s), reconnecting in %s (attempt %d)…",
			context, backoff, attempt,
		))

		timer := time.NewTimer(backoff)
		select {
		case <-mc.done:
			timer.Stop()
			return fmt.Errorf("activemq: reconnect aborted, shutting down (%s)", context)
		case <-timer.C:
		}

		if mc.isShuttingDown() {
			return fmt.Errorf("activemq: reconnect aborted, shutting down (%s)", context)
		}

		if err := mc.dial(); err != nil {
			logger.Error(fmt.Sprintf("activemq: reconnect failed: %v", err))
			backoff *= backoffMultiplier
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			continue
		}

		logger.Info(fmt.Sprintf("activemq: reconnected successfully (%s)", context))
		return nil
	}
}

// subscribeCurrent subscribes on the current live connection and returns the
// subscription together with the generation the subscription belongs to.
func (mc *managedConn) subscribeCurrent(destination string, ack stomp.AckMode,
	opts ...func(*frame.Frame) error) (*stomp.Subscription, uint64, error) {
	conn, generation := mc.getConnAndGeneration()
	if conn == nil {
		return nil, generation, fmt.Errorf("activemq: no active connection available for subscription")
	}

	sub, err := conn.Subscribe(destination, ack, opts...)
	if err != nil {
		return nil, generation, err
	}

	return sub, generation, nil
}

// -----------------------------------------------------------------------
// Queue connections
// -----------------------------------------------------------------------

// queueConns holds the two connections of one queue. The producer and the
// consumer do not share a connection: go-stomp writes frames and hands received
// messages to the subscription on the same goroutine of a connection, so a
// consumer that falls behind would also block the sends of the request path,
// and a reconnect for a failed send would also end the subscription.
type queueConns struct {
	addr     string
	username string
	password string
	tlsCfg   config.TLSConfig

	// producer sends the messages. It is connected when the queue is made.
	producer *managedConn

	mu sync.Mutex
	// consumer receives the messages. It is connected when the consumer starts.
	consumer *managedConn
	// starting is true while the consumer connection is dialed. The dial runs
	// without mu, so that Close does not wait for it.
	starting bool
	closed   bool
}

func newQueueConns(addr, username, password string, tlsCfg config.TLSConfig) (*queueConns, error) {
	producer, err := newManagedConn(addr, username, password, tlsCfg)
	if err != nil {
		return nil, err
	}
	return &queueConns{addr: addr, username: username, password: password, tlsCfg: tlsCfg, producer: producer}, nil
}

// openConsumer connects the consumer connection of the queue. It dials without
// holding mu, so a Close during the dial returns at once. The dial then ends
// with an error, and its connection is closed.
func (qc *queueConns) openConsumer() (*managedConn, error) {
	qc.mu.Lock()
	switch {
	case qc.closed:
		qc.mu.Unlock()
		return nil, errors.New("activemq: the queue is closed")
	case qc.consumer != nil || qc.starting:
		qc.mu.Unlock()
		return nil, errors.New("activemq: the consumer is already started")
	}
	qc.starting = true
	qc.mu.Unlock()

	mc, err := newManagedConn(qc.addr, qc.username, qc.password, qc.tlsCfg)

	qc.mu.Lock()
	qc.starting = false
	if err == nil && qc.closed {
		err = errors.New("activemq: the queue was closed while the consumer connected")
		qc.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), retireTimeout)
		defer cancel()
		_ = mc.closeWithin(ctx)
		return nil, err
	}
	if err == nil {
		qc.consumer = mc
	}
	qc.mu.Unlock()
	return mc, err
}

// releaseConsumer closes a consumer connection that could not subscribe, so
// that the consumer can start again.
func (qc *queueConns) releaseConsumer(mc *managedConn) {
	qc.mu.Lock()
	if qc.consumer == mc {
		qc.consumer = nil
	}
	qc.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), retireTimeout)
	defer cancel()
	_ = mc.closeWithin(ctx)
}

// close stops the consumer and disconnects both connections inside ctx. The
// two connections close at the same time, so that a connection that overruns
// the deadline does not delay the other one. Safe to call more than once.
func (qc *queueConns) close(ctx context.Context) error {
	qc.mu.Lock()
	qc.closed = true
	consumer := qc.consumer
	qc.mu.Unlock()

	consumerErr := make(chan error, 1)
	go func() {
		if consumer == nil {
			consumerErr <- nil
			return
		}
		consumerErr <- consumer.closeWithin(ctx)
	}()
	producerErr := qc.producer.closeWithin(ctx)
	return errors.Join(<-consumerErr, producerErr)
}

// -----------------------------------------------------------------------
// ProfileQueue
// -----------------------------------------------------------------------

// ProfileQueue is the ActiveMQ-backed ProfileUnificationQueue.
type ProfileQueue struct {
	*queueConns
	destination string
}

// NewProfileQueue connects to the broker and returns a ProfileQueue that sends to the destination.
func NewProfileQueue(addr, username, password, destination string, tlsCfg config.TLSConfig) (*ProfileQueue, error) {
	conns, err := newQueueConns(addr, username, password, tlsCfg)
	if err != nil {
		return nil, fmt.Errorf("activemq: failed to connect for profile queue: %w", err)
	}
	return &ProfileQueue{queueConns: conns, destination: destination}, nil
}

// Enqueue marshals the profile to JSON and sends it to ActiveMQ.
//
// Retry policy: if the initial send fails on a dead connection, Enqueue
// reconnects once and retries a single time. A send timeout is different: the
// broker is busy (for example under producer flow control), so the connection
// is kept, and Enqueue returns the error. A reconnect would not make the broker
// faster, and the close of the old connection could discard sends that are
// still queued in go-stomp. This is intentionally
// limited compared to the unlimited-retry loop in Start, because Enqueue is
// called in the request path where blocking indefinitely is unacceptable.
// Callers that need stronger delivery guarantees should persist the item and
// retry externally.
func (q *ProfileQueue) Enqueue(profile profileModel.Profile) error {
	data, err := json.Marshal(profile)
	if err != nil {
		return fmt.Errorf("activemq: failed to marshal profile %s: %w", profile.ProfileID, err)
	}

	if err := q.producer.send(q.destination, data); err != nil {
		if errors.Is(err, stomp.ErrMsgSendTimeout) {
			return fmt.Errorf("activemq: the broker did not take profile %s in time: %w", profile.ProfileID, err)
		}
		log.GetLogger().Error(fmt.Sprintf(
			"activemq: send failed for profile %s, will reconnect and retry: %v",
			profile.ProfileID, err))

		if reconnErr := q.producer.reconnectWithBackoff("profile enqueue", 1); reconnErr != nil {
			return fmt.Errorf("activemq: send failed for profile %s: %w", profile.ProfileID, reconnErr)
		}

		// Single retry after reconnect.
		if retryErr := q.producer.send(q.destination, data); retryErr != nil {
			return fmt.Errorf("activemq: retry send failed for profile %s: %w", profile.ProfileID, retryErr)
		}
	}
	return nil
}

// Start subscribes to the destination and launches a consumer goroutine that
// hands each message to one of workers goroutines.
//
// Delivery: the subscription acknowledges each message on its own
// (client-individual), after its handler returns nil, and asks the broker for
// no more unacknowledged messages than there are workers. A message whose
// handler returns an error stays unacknowledged, and the broker delivers it
// again once this connection ends, so a job that a stopping instance did not
// finish is not lost. A message that cannot be read is acknowledged and
// dropped, since a second delivery cannot read it either.
//
// Retry policy: the consumer loop retries forever (maxAttempts=0) with
// exponential backoff when the subscription is lost, because the consumer is
// a long-lived background goroutine that must stay alive for the lifetime of
// the process. The loop exits cleanly when Close is called, which signals
// shutdown via the done channel. If a subscription closes because its
// underlying connection was intentionally retired during a managed reconnect,
// the consumer simply re-subscribes on the current connection instead of
// reconnecting again.
func (q *ProfileQueue) Start(handler func(profileModel.Profile) error, workers int) error {
	workers = max(workers, 1)
	mc, err := q.openConsumer()
	if err != nil {
		return fmt.Errorf("activemq: failed to connect the consumer of profile queue %s: %w", q.destination, err)
	}
	subscribe := func() (*stomp.Subscription, uint64, error) {
		return mc.subscribeCurrent(q.destination, stomp.AckClientIndividual,
			stomp.SubscribeOpt.Header(prefetchHeader, strconv.Itoa(workers)))
	}

	sub, subGen, err := subscribe()
	if err != nil {
		q.releaseConsumer(mc)
		return fmt.Errorf("activemq: failed to subscribe to profile queue %s: %w", q.destination, err)
	}

	deliveries := make(chan *stomp.Message)
	for range workers {
		go func() {
			defer utils.RecoverPanic("activemq profile unification worker")
			for msg := range deliveries {
				q.process(msg, handler)
			}
		}()
	}

	go func() {
		// Closing deliveries ends the workers. It is deferred first so that it
		// runs last, after a panic has been recovered.
		defer close(deliveries)
		defer utils.RecoverPanic("activemq consumer loop")
		for {
			msg, ok := <-sub.C
			if !ok {
				if mc.isShuttingDown() {
					log.GetLogger().Info("activemq: profile queue consumer stopped (shutdown)")
					return
				}

				_, currentGen := mc.getConnAndGeneration()

				// The subscription belongs to an older connection generation that
				// was intentionally retired. Re-subscribe on the current live
				// connection instead of reconnecting again.
				if subGen != currentGen {
					log.GetLogger().Info(
						"activemq: profile queue subscription closed on retired connection, " +
							"re-subscribing on current connection",
					)
					newSub, newGen, err := subscribe()
					if err != nil {
						log.GetLogger().Error(fmt.Sprintf(
							"activemq: failed to re-subscribe to profile queue on current connection: %v", err,
						))
						continue
					}
					sub = newSub
					subGen = newGen
					continue
				}

				log.GetLogger().Error("activemq: profile queue subscription channel closed, reconnecting…")
				if err := mc.reconnectWithBackoff("profile consumer", 0); err != nil {
					log.GetLogger().Info(fmt.Sprintf(
						"activemq: profile queue consumer exiting: %v", err,
					))
					return
				}

				newSub, newGen, err := subscribe()
				if err != nil {
					log.GetLogger().Error(fmt.Sprintf(
						"activemq: failed to re-subscribe to profile queue: %v", err,
					))
					continue
				}
				sub = newSub
				subGen = newGen
				continue
			}

			if msg.Err != nil {
				log.GetLogger().Error(fmt.Sprintf(
					"activemq: error receiving profile message: %v", msg.Err,
				))
				continue
			}

			select {
			case deliveries <- msg:
			case <-mc.done:
				// Left unacknowledged, so the broker delivers it again.
				log.GetLogger().Info("activemq: profile queue consumer stopped (shutdown)")
				return
			}
		}
	}()

	return nil
}

// process runs the handler for one message and acknowledges the message when
// the handler is done with it.
func (q *ProfileQueue) process(msg *stomp.Message, handler func(profileModel.Profile) error) {
	var profile profileModel.Profile
	if err := json.Unmarshal(msg.Body, &profile); err != nil {
		log.GetLogger().Error(fmt.Sprintf(
			"activemq: failed to unmarshal profile message, dropping it: %v", err,
		))
		q.ack(msg)
		return
	}

	// A handler that panics would panic again on a second delivery, so the
	// message is acknowledged as done.
	var err error
	func() {
		defer utils.RecoverPanic("activemq profile unification handler")
		err = handler(profile)
	}()
	if err != nil {
		log.GetLogger().Info(fmt.Sprintf(
			"activemq: profile %s was not unified, so the broker will deliver it again: %v",
			profile.ProfileID, err))
		return
	}
	q.ack(msg)
}

// ack acknowledges a message on the connection it arrived on.
func (q *ProfileQueue) ack(msg *stomp.Message) {
	if msg.Conn == nil {
		return
	}
	if err := msg.Conn.Ack(msg); err != nil {
		// The connection the message came on has ended, so the broker
		// delivers the message again. The handler is safe to run twice.
		log.GetLogger().Warn(fmt.Sprintf(
			"activemq: failed to acknowledge a profile message, the broker will deliver it again: %v", err,
		))
	}
}

// Close signals the consumer goroutine to stop and disconnects from ActiveMQ
// inside ctx. Safe to call more than once.
func (q *ProfileQueue) Close(ctx context.Context) error {
	return q.close(ctx)
}

// -----------------------------------------------------------------------
// SchemaSyncQueue
// -----------------------------------------------------------------------

// SchemaSyncQueue is the ActiveMQ-backed SchemaSyncQueue.
type SchemaSyncQueue struct {
	*queueConns
	destination string
}

// NewSchemaSyncQueue connects to the broker and returns a SchemaSyncQueue that sends to the destination.
func NewSchemaSyncQueue(
	addr, username, password, destination string,
	tlsCfg config.TLSConfig,
) (*SchemaSyncQueue, error) {
	conns, err := newQueueConns(addr, username, password, tlsCfg)
	if err != nil {
		return nil, fmt.Errorf("activemq: failed to connect for schema sync queue: %w", err)
	}
	return &SchemaSyncQueue{queueConns: conns, destination: destination}, nil
}

// Enqueue marshals the schema sync to JSON and sends it to ActiveMQ.
// See ProfileQueue.Enqueue for retry-policy rationale.
func (q *SchemaSyncQueue) Enqueue(sync schemaModel.ProfileSchemaSync) error {
	data, err := json.Marshal(sync)
	if err != nil {
		return fmt.Errorf("activemq: failed to marshal schema sync for tenant %s: %w", sync.OrgHandle, err)
	}

	if err := q.producer.send(q.destination, data); err != nil {
		if errors.Is(err, stomp.ErrMsgSendTimeout) {
			return fmt.Errorf("activemq: the broker did not take the schema sync for tenant %s in time: %w",
				sync.OrgHandle, err)
		}
		log.GetLogger().Error(fmt.Sprintf(
			"activemq: send failed for schema sync tenant %s, will reconnect and retry: %v",
			sync.OrgHandle, err))

		if reconnErr := q.producer.reconnectWithBackoff("schema sync enqueue", 1); reconnErr != nil {
			return fmt.Errorf("activemq: send failed for schema sync tenant %s: %w", sync.OrgHandle, reconnErr)
		}

		if retryErr := q.producer.send(q.destination, data); retryErr != nil {
			return fmt.Errorf("activemq: retry send failed for schema sync tenant %s: %w", sync.OrgHandle, retryErr)
		}
	}
	return nil
}

// Start subscribes to the destination and launches a consumer goroutine.
// See ProfileQueue.Start for retry-policy rationale.
func (q *SchemaSyncQueue) Start(handler func(schemaModel.ProfileSchemaSync)) error {
	mc, err := q.openConsumer()
	if err != nil {
		return fmt.Errorf("activemq: failed to connect the consumer of schema sync queue %s: %w", q.destination, err)
	}
	sub, subGen, err := mc.subscribeCurrent(q.destination, stomp.AckAuto)
	if err != nil {
		q.releaseConsumer(mc)
		return fmt.Errorf("activemq: failed to subscribe to schema sync queue %s: %w", q.destination, err)
	}

	go func() {
		defer utils.RecoverPanic("activemq consumer loop")
		for {
			msg, ok := <-sub.C
			if !ok {
				if mc.isShuttingDown() {
					log.GetLogger().Info("activemq: schema sync consumer stopped (shutdown)")
					return
				}

				_, currentGen := mc.getConnAndGeneration()

				if subGen != currentGen {
					log.GetLogger().Info(
						"activemq: schema sync subscription closed on retired connection, " +
							"re-subscribing on current connection",
					)
					newSub, newGen, err := mc.subscribeCurrent(q.destination, stomp.AckAuto)
					if err != nil {
						log.GetLogger().Error(fmt.Sprintf(
							"activemq: failed to re-subscribe to schema sync queue on current connection: %v", err,
						))
						continue
					}
					sub = newSub
					subGen = newGen
					continue
				}

				log.GetLogger().Error("activemq: schema sync subscription channel closed, reconnecting…")
				if err := mc.reconnectWithBackoff("schema sync consumer", 0); err != nil {
					log.GetLogger().Info(fmt.Sprintf(
						"activemq: schema sync consumer exiting: %v", err,
					))
					return
				}

				newSub, newGen, err := mc.subscribeCurrent(q.destination, stomp.AckAuto)
				if err != nil {
					log.GetLogger().Error(fmt.Sprintf(
						"activemq: failed to re-subscribe to schema sync queue: %v", err,
					))
					continue
				}
				sub = newSub
				subGen = newGen
				continue
			}

			if msg.Err != nil {
				log.GetLogger().Error(fmt.Sprintf(
					"activemq: error receiving schema sync message: %v", msg.Err))
				continue
			}

			var sync schemaModel.ProfileSchemaSync
			if err := json.Unmarshal(msg.Body, &sync); err != nil {
				log.GetLogger().Error(fmt.Sprintf(
					"activemq: failed to unmarshal schema sync message: %v", err))
				continue
			}
			func() {
				defer utils.RecoverPanic("activemq schema sync handler")
				handler(sync)
			}()
		}
	}()
	return nil
}

// Close signals the consumer goroutine to stop and disconnects from ActiveMQ
// inside ctx. Safe to call more than once.
func (q *SchemaSyncQueue) Close(ctx context.Context) error {
	return q.close(ctx)
}
