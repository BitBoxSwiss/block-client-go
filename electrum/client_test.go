// Copyright 2022 Shift Crypto AG
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package electrum

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/BitBoxSwiss/block-client-go/electrum/types"
	"github.com/BitBoxSwiss/block-client-go/jsonrpc/test"
	jsonrpctypes "github.com/BitBoxSwiss/block-client-go/jsonrpc/types"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

func TestConnectFail(t *testing.T) {
	// We launch a server so we are sure that the port we try to connect to is unused and not
	// listened on.
	server := test.NewServer(t)
	server.Close()
	_, err := Connect(&Options{
		Dial: func() (net.Conn, error) {
			return net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", server.Port), time.Second)
		},
	})
	require.Error(t, err)
}

// A busy handshake must close the socket without repeating server.version.
func TestConnectBusy(t *testing.T) {
	conn, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	require.NoError(t, peer.SetDeadline(time.Now().Add(time.Second)))
	done := make(chan error, 1)
	go func() {
		_, err := Connect(&Options{
			Dial:            func() (net.Conn, error) { return conn, nil },
			SoftwareVersion: "testclient",
		})
		done <- err
	}()
	var request jsonrpctypes.Request
	reader := json.NewDecoder(peer)
	require.NoError(t, reader.Decode(&request))
	require.Equal(t, "server.version", request.Method)
	busy := json.RawMessage(`{"code":-102,"message":"busy"}`)
	test.Write(t, peer, &jsonrpctypes.Response{JSONRPC: jsonrpctypes.JSONRPC, ID: &request.ID, Error: &busy})
	require.ErrorIs(t, reader.Decode(&request), io.EOF)
	require.EqualError(t, <-done, "busy")
}

// A valid server.version reply cannot establish a usable connection if
// writing the rest of the handshake fails.
func TestConnectReplyBeforeWriteError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		var client *Client
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			client, err = Connect(&Options{
				Dial:            func() (net.Conn, error) { return conn, nil },
				SoftwareVersion: "testclient",
				PingInterval:    -1,
			})
		}()

		// Reply before consuming the newline so that closing the peer fails Write.
		var request jsonrpctypes.Request
		require.NoError(t, json.NewDecoder(iotest.OneByteReader(peer)).Decode(&request))
		require.Equal(t, "server.version", request.Method)
		test.Write(t, peer, &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult([]string{"testserver", "1.5"}),
		})
		synctest.Wait()
		require.NoError(t, peer.Close())
		<-done
		require.Error(t, err)
		require.Nil(t, client)
	})
}

func TestPing(t *testing.T) {
	ch := make(chan struct{})
	server := test.NewServer(t)
	var counter atomic.Uint32
	server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		switch request.Method {
		case "server.version":
			require.Equal(t, []interface{}{"testclient", "1.4"}, request.Params)
			return &jsonrpctypes.Response{
				JSONRPC: jsonrpctypes.JSONRPC,
				ID:      &request.ID,
				Result:  test.ToResult([]string{"testserver", "1.5"}),
			}
		case "server.ping":
			if counter.Add(1) == 10 {
				close(ch)
			}
			require.Equal(t, []interface{}{}, request.Params)
			return &jsonrpctypes.Response{
				JSONRPC: jsonrpctypes.JSONRPC,
				ID:      &request.ID,
				Result:  test.ToResult(nil),
			}
		default:
			require.Fail(t, "unexpected method call: %s", request.Method)
			return nil
		}
	})

	client, err := Connect(&Options{
		Dial: func() (net.Conn, error) {
			return net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", server.Port), time.Second)
		},
		PingInterval:    time.Millisecond,
		SoftwareVersion: "testclient",
	})
	require.NoError(t, err)
	defer client.Close()
	select {
	case <-ch:
	case <-time.After(time.Second):
		require.Fail(t, "timeout")
	}
}

type clientTestsuite struct {
	suite.Suite

	server *test.Server
	client *Client
}

func (s *clientTestsuite) SetupTest() {
	s.server = test.NewServer(s.T())
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "server.version", request.Method)
		require.Equal(s.T(), []interface{}{"testclient", "1.4"}, request.Params)
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult([]string{"testserver", "1.5"}),
		}
	})
	client, err := Connect(&Options{
		Dial: func() (net.Conn, error) {
			return net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", s.server.Port), time.Second)
		},
		MethodTimeout:   time.Second,
		PingInterval:    -1,
		SoftwareVersion: "testclient",
	})
	require.NoError(s.T(), err)
	s.server.OnRequest.Set(nil)
	s.client = client
}

func (s *clientTestsuite) TearDownTest() {
	s.server.Close()
}

func TestClient(t *testing.T) {
	suite.Run(t, &clientTestsuite{})
}

// net.Pipe lets synctest advance the clock through RPC timeouts and backoff.
func retryClient(t *testing.T, respond func(net.Conn, string) *jsonrpctypes.Response) *Client {
	t.Helper()
	conn, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	go func() {
		reader := json.NewDecoder(peer)
		for {
			var req jsonrpctypes.Request
			if err := reader.Decode(&req); err != nil {
				return
			}
			var reply *jsonrpctypes.Response
			if req.Method == "server.version" {
				reply = &jsonrpctypes.Response{Result: test.ToResult([]string{"testserver", "1.5"})}
			} else {
				reply = respond(peer, req.Method)
			}
			if reply != nil {
				reply.ID, reply.JSONRPC = &req.ID, jsonrpctypes.JSONRPC
				test.Write(t, peer, reply)
			}
		}
	}()
	client, err := Connect(&Options{
		Dial:            func() (net.Conn, error) { return conn, nil },
		SoftwareVersion: "testclient",
		MethodTimeout:   time.Second,
		PingInterval:    -1,
	})
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client
}

// A busy subscription delays new reads on the same connection. Both types of
// subscription retry their initial call without duplicating notifications.
func TestBusySubscriptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const script = "blockchain.scripthash.subscribe"
		const headers = "blockchain.headers.subscribe"
		start := time.Now()
		var firstHeader time.Time
		calls := map[string]int{}
		client := retryClient(t, func(conn net.Conn, method string) *jsonrpctypes.Response {
			calls[method]++
			if calls[method] == 1 {
				if method == headers {
					firstHeader = time.Now()
				}
				busy := json.RawMessage(`{"code":-102,"message":"busy"}`)
				return &jsonrpctypes.Response{Error: &busy}
			}
			notification := &jsonrpctypes.Response{JSONRPC: jsonrpctypes.JSONRPC, Method: &method}
			if method == script {
				notification.Params = test.ToResult([]string{"hash", "changed"})
				test.Write(t, conn, notification)
				return &jsonrpctypes.Response{Result: test.ToResult(nil)}
			}
			notification.Params = test.ToResult([]types.Header{{Height: 11}})
			test.Write(t, conn, notification)
			return &jsonrpctypes.Response{Result: test.ToResult(types.Header{Height: 10})}
		})
		events := make(chan string, 8)
		client.ScriptHashSubscribeWithReply(t.Context(), "hash",
			func(status string, err error) { events <- fmt.Sprintf("reply %q %v", status, err) },
			func(status string) { events <- status },
		)
		synctest.Wait()
		client.HeadersSubscribe(t.Context(), func(h *types.Header, err error) {
			if err != nil {
				events <- err.Error()
				return
			}
			events <- fmt.Sprint(h.Height)
		})
		time.Sleep(8 * time.Second)
		synctest.Wait()
		require.GreaterOrEqual(t, firstHeader.Sub(start), 2*time.Second)
		require.Equal(t, map[string]int{script: 2, headers: 2}, calls)
		close(events)
		var got []string
		for event := range events {
			got = append(got, event)
		}
		require.ElementsMatch(t, []string{`reply "" <nil>`, "changed", "10", "11"}, got)
	})
}

// A method timeout and a busy reply share a bounded retry budget. Exhaustion
// reports the final error to the caller and to the failover handler.
func TestReadRetryLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls []time.Time
		client := retryClient(t, func(net.Conn, string) *jsonrpctypes.Response {
			calls = append(calls, time.Now())
			if len(calls) == 1 {
				return nil
			}
			busy := json.RawMessage(`{"code":-102,"message":"busy"}`)
			return &jsonrpctypes.Response{Error: &busy}
		})
		failures := make(chan error, 3)
		client.SetOnError(func(err error) { failures <- err })
		_, err := client.TransactionGet(t.Context(), "tx")
		synctest.Wait()
		var rpcErr *jsonrpctypes.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, -102, rpcErr.Code)
		require.EqualError(t, err, "busy")
		require.Len(t, failures, 1)
		require.ErrorIs(t, <-failures, err)
		require.Len(t, calls, 3)
		require.GreaterOrEqual(t, calls[1].Sub(calls[0]), 3*time.Second)
		require.GreaterOrEqual(t, calls[2].Sub(calls[1]), 4*time.Second)
	})
}

// Pings and broadcasts remain single attempts. A busy ping confirms liveness,
// and waiting reads must stop promptly on caller cancellation or disconnect.
func TestBusyPingAndBroadcast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls []string
		client := retryClient(t, func(_ net.Conn, method string) *jsonrpctypes.Response {
			calls = append(calls, method)
			busy := json.RawMessage(`{"code":-102,"message":"busy"}`)
			return &jsonrpctypes.Response{Error: &busy}
		})
		require.NoError(t, client.ping())
		_, err := client.TransactionBroadcast(t.Context(), "tx")
		require.EqualError(t, err, "busy")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err = client.RelayFee(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		done := make(chan error, 1)
		go func() {
			_, err := client.ScriptHashGetHistory(t.Context(), "hash")
			done <- err
		}()
		synctest.Wait()
		require.Empty(t, done)
		client.Close()
		synctest.Wait()
		require.Len(t, done, 1)
		require.ErrorIs(t, <-done, net.ErrClosed)
		require.Equal(t, []string{"server.ping", "blockchain.transaction.broadcast"}, calls)
	})
}

func (s *clientTestsuite) TestScriptHashGetHistory() {
	expectedResponse := types.TxHistory([]*types.TxInfo{
		{Height: 0, TxHash: "testhash"},
		{Height: 1, TxHash: "testhash2"},
	})
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.scripthash.get_history", request.Method)
		require.Equal(s.T(), []interface{}{"testscripthash"}, request.Params)
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(expectedResponse),
		}
	})
	response, err := s.client.ScriptHashGetHistory(context.Background(), "testscripthash")
	require.NoError(s.T(), err)
	require.Equal(s.T(), expectedResponse, response)
}

func (s *clientTestsuite) TestTransactionGet() {
	expectedResponse := []byte("\xaa\xbb\xcc")
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.transaction.get", request.Method)
		require.Equal(s.T(), []interface{}{"testtxhash"}, request.Params)
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(hex.EncodeToString(expectedResponse)),
		}
	})
	response, err := s.client.TransactionGet(context.Background(), "testtxhash")
	require.NoError(s.T(), err)
	require.Equal(s.T(), expectedResponse, response)
}

func (s *clientTestsuite) TestTransactionGetCancel() {
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error)
	go func() {
		_, err := s.client.TransactionGet(ctx, "testtxhash")
		errCh <- err
	}()
	cancel()
	select {
	case err := <-errCh:
		require.ErrorIs(s.T(), err, context.Canceled)
	case <-time.After(2 * time.Second):
		require.Fail(s.T(), "timeoout")
	}
}

func (s *clientTestsuite) TestHeadersSubscribe() {
	latestHeader := &types.Header{Height: 10}
	numNotifiedHeaders := 1000
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.headers.subscribe", request.Method)
		require.Equal(s.T(), []interface{}{}, request.Params)
		// Mock some notifications.
		go func() {
			for i := 0; i < numNotifiedHeaders; i++ {
				test.Write(s.T(), conn, &jsonrpctypes.Response{
					JSONRPC: jsonrpctypes.JSONRPC,
					Method:  &request.Method,
					Params:  test.ToResult([]interface{}{&types.Header{Height: 11 + i}}),
				})
			}
		}()
		// Method response.
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(latestHeader),
		}
	})
	receivedHeadersCh := make(chan *types.Header)
	onHeader := func(header *types.Header, err error) {
		require.NoError(s.T(), err)
		receivedHeadersCh <- header
	}
	s.client.HeadersSubscribe(context.Background(), onHeader)

	// A set structure as the notifications can come out of order.
	receivedHeaders := map[int]struct{}{}
	expectedHeaders := map[int]struct{}{}
	for i := 0; i < numNotifiedHeaders+1; i++ {
		expectedHeaders[latestHeader.Height+i] = struct{}{}
		select {
		case header := <-receivedHeadersCh:
			receivedHeaders[header.Height] = struct{}{}
		case <-time.After(time.Second):
			require.Fail(s.T(), "timeout")
		}
	}
	require.Equal(s.T(), expectedHeaders, receivedHeaders)
}

func (s *clientTestsuite) TestScriptHashSubscribe() {
	numNotifications := 1000
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.scripthash.subscribe", request.Method)
		scriptHashHex := request.Params[0].(string)
		// Send a few notifications.
		go func() {
			for i := 0; i < numNotifications; i++ {
				test.Write(s.T(), conn, &jsonrpctypes.Response{
					JSONRPC: jsonrpctypes.JSONRPC,
					Method:  &request.Method,
					Params:  test.ToResult([]interface{}{scriptHashHex, fmt.Sprintf("status-%s-%d", scriptHashHex, i+1)}),
				})
			}
		}()
		// Method response.
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(fmt.Sprintf("status-%s-0", scriptHashHex)),
		}
	})

	numTests := 10
	ch := make(chan string)
	for testCnt := 1; testCnt <= numTests; testCnt++ {
		s.client.ScriptHashSubscribe(
			context.Background(),
			fmt.Sprintf("hash-%d", testCnt),
			func(status string, err error) {
				require.NoError(s.T(), err)
				ch <- status
			},
		)
	}
	receivedStatuses := map[string]struct{}{}
	for i := 0; i < (numNotifications+1)*numTests; i++ {
		select {
		case status := <-ch:
			receivedStatuses[status] = struct{}{}
		case <-time.After(time.Second):
			require.Fail(s.T(), "timeout")
		}
	}
	for testCnt := 1; testCnt <= numTests; testCnt++ {
		for i := 0; i < numNotifications+1; i++ {
			expectedStatus := fmt.Sprintf("status-hash-%d-%d", testCnt, i)
			_, ok := receivedStatuses[expectedStatus]
			require.True(s.T(), ok, "notification missing: %s", expectedStatus)
		}
	}
}

// A notification for an already subscribed hash can arrive before the RPC reply.
// Only the matching request ID should resolve the initial subscription.
func (s *clientTestsuite) TestScriptHashSubscribeWithReply() {
	allowReply := make(chan struct{})
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		test.Write(s.T(), conn, &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			Method:  &request.Method,
			Params:  test.ToResult([]string{"hash", "changed"}),
		})
		<-allowReply
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult("initial"),
		}
	})
	callbacks := make(chan string, 2)
	s.client.ScriptHashSubscribeWithReply(context.Background(), "hash",
		func(status string, err error) { callbacks <- fmt.Sprintf("reply %s %v", status, err) },
		func(status string) { callbacks <- "notification " + status },
	)
	select {
	case got := <-callbacks:
		close(allowReply)
		require.Equal(s.T(), "notification changed", got)
	case <-time.After(time.Second):
		close(allowReply)
		s.T().Fatal("missing notification")
	}
	select {
	case got := <-callbacks:
		require.Equal(s.T(), "reply initial <nil>", got)
	case <-time.After(time.Second):
		s.T().Fatal("missing reply")
	}
}

// Only callers that missed the latest conflicting notification need a fresh
// subscribe. They share that request and all listeners keep receiving updates.
func TestSharedScriptHashSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan net.Conn, 4)
		reply := make(chan string)
		client := retryClient(t, func(conn net.Conn, method string) *jsonrpctypes.Response {
			requests <- conn
			return &jsonrpctypes.Response{Result: test.ToResult(<-reply)}
		})
		type replyEvent struct{ caller, status string }
		replies := make(chan replyEvent, 4)
		notifications := make(chan string, 10)
		subscribe := func(name string) {
			client.ScriptHashSubscribeWithReply(t.Context(), "hash",
				func(status string, err error) {
					if err != nil {
						t.Errorf("unexpected subscription error: %v", err)
					}
					replies <- replyEvent{name, status}
				},
				func(status string) { notifications <- name + " " + status },
			)
		}
		subscribe("first")
		conn := <-requests
		method := "blockchain.scripthash.subscribe"
		notify := func(status any) {
			test.Write(t, conn, &jsonrpctypes.Response{
				JSONRPC: jsonrpctypes.JSONRPC, Method: &method, Params: test.ToResult([]any{"hash", status}),
			})
		}
		notify("initial")
		require.Equal(t, "first initial", <-notifications)
		subscribe("second")
		notify("early")
		require.ElementsMatch(t, []string{"first early", "second early"}, []string{<-notifications, <-notifications})
		subscribe("third")
		subscribe("fourth")
		synctest.Wait()
		require.Empty(t, replies)
		reply <- "initial"
		synctest.Wait()
		require.Len(t, replies, 2)
		require.ElementsMatch(t, []replyEvent{{"first", "initial"}, {"second", "initial"}}, []replyEvent{<-replies, <-replies})
		require.Len(t, requests, 1)
		<-requests
		reply <- "fresh"
		require.ElementsMatch(t, []replyEvent{{"third", "fresh"}, {"fourth", "fresh"}}, []replyEvent{<-replies, <-replies})
		subscribe("fifth")
		require.Equal(t, replyEvent{"fifth", "fresh"}, <-replies)

		notify("new")
		notify(nil)
		synctest.Wait()
		require.Len(t, notifications, 10)
		subscribe("sixth")
		require.Equal(t, replyEvent{"sixth", ""}, <-replies)
		require.Empty(t, requests)
	})
}

// A timed-out or canceled subscribe can still send an old notification during
// backoff or while the replacement write is blocked. A caller that missed it
// must get a fresh status on conflict.
func TestScriptHashStatusBeforeRetry(t *testing.T) {
	for _, scenario := range []string{"timeout", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				first := make(chan net.Conn, 1)
				readNext := make(chan struct{})
				client := retryClient(t, func(conn net.Conn, _ string) *jsonrpctypes.Response {
					if calls.Add(1) == 1 {
						first <- conn
						<-readNext
						return nil
					}
					return &jsonrpctypes.Response{Result: test.ToResult("live")}
				})
				type reply struct {
					status string
					err    error
				}
				subscribe := func(ctx context.Context) <-chan reply {
					result := make(chan reply, 1)
					client.ScriptHashSubscribeWithReply(ctx, "hash", func(status string, err error) {
						result <- reply{status, err}
					}, func(string) {})
					return result
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				original := subscribe(ctx)
				conn := <-first
				if scenario == "timeout" {
					time.Sleep(time.Second) // Let the first attempt time out.
				} else {
					cancel()
					require.ErrorIs(t, (<-original).err, context.Canceled)
					// The server is still processing the first request.
					original = subscribe(t.Context())
				}
				synctest.Wait()
				method := "blockchain.scripthash.subscribe"
				test.Write(t, conn, &jsonrpctypes.Response{
					JSONRPC: jsonrpctypes.JSONRPC, Method: &method, Params: test.ToResult([]any{"hash", nil}),
				})
				synctest.Wait()
				require.EqualValues(t, 1, calls.Load())
				joining := subscribe(t.Context())
				close(readNext)
				require.Equal(t, reply{status: "live"}, <-original)
				require.Equal(t, reply{status: "live"}, <-joining)
				require.Equal(t, reply{status: "live"}, <-subscribe(t.Context()))
				require.EqualValues(t, 3, calls.Load())
			})
		})
	}
}

// A conflict alone should not cause another RPC. If a later caller's refresh
// fails, the original listener must still receive and cache new notifications.
func TestScriptHashRefreshFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests int
		client := retryClient(t, func(conn net.Conn, method string) *jsonrpctypes.Response {
			requests++
			if requests == 1 {
				test.Write(t, conn, &jsonrpctypes.Response{
					JSONRPC: jsonrpctypes.JSONRPC, Method: &method, Params: test.ToResult([]string{"hash", "early"}),
				})
				return &jsonrpctypes.Response{Result: test.ToResult("initial")}
			}
			rejected := json.RawMessage(`{"code":1,"message":"rejected"}`)
			return &jsonrpctypes.Response{Error: &rejected}
		})
		replies := make(chan string, 3)
		notify := make(chan string, 3)
		subscribe := func(name string) {
			client.ScriptHashSubscribeWithReply(t.Context(), "hash",
				func(status string, err error) { replies <- fmt.Sprintf("%q %v", status, err) },
				func(status string) { notify <- name + " " + status },
			)
		}
		subscribe("first")
		require.Equal(t, "first early", <-notify)
		require.Equal(t, `"initial" <nil>`, <-replies)
		synctest.Wait()
		require.Equal(t, 1, requests)
		subscribe("second")
		require.Equal(t, `"" rejected`, <-replies)
		client.onNotification("blockchain.scripthash.subscribe", test.ToResult([]string{"hash", "new"}))
		synctest.Wait()
		require.Len(t, notify, 1)
		require.Equal(t, "first new", <-notify)
		subscribe("third")
		require.Equal(t, `"new" <nil>`, <-replies)
		require.Equal(t, 2, requests)
	})
}

// Canceling the first caller must leave the other caller's request running.
// A successful registration survives its request context, until the socket closes.
func TestSharedScriptHashCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests int
		reply := make(chan struct{})
		client := retryClient(t, func(net.Conn, string) *jsonrpctypes.Response {
			requests++
			<-reply
			return &jsonrpctypes.Response{Result: test.ToResult(nil)}
		})
		subscribe := func(ctx context.Context) <-chan error {
			result := make(chan error, 2)
			client.ScriptHashSubscribe(ctx, "hash", func(_ string, err error) { result <- err })
			return result
		}
		ctx, cancel := context.WithCancel(t.Context())
		first := subscribe(ctx)
		otherCtx, cancelOther := context.WithCancel(t.Context())
		other := subscribe(otherCtx)
		cancel()
		require.ErrorIs(t, <-first, context.Canceled)
		close(reply)
		require.NoError(t, <-other)
		cancelOther()
		require.ErrorIs(t, <-subscribe(ctx), context.Canceled)
		require.NoError(t, <-subscribe(t.Context()))
		client.onNotification("blockchain.scripthash.subscribe", test.ToResult([]string{"hash", "changed"}))
		synctest.Wait()
		require.Empty(t, first)
		require.Len(t, other, 1)
		require.Equal(t, 1, requests)
		client.Close()
		require.ErrorIs(t, <-subscribe(t.Context()), net.ErrClosed)
	})
}

// Canceling all waiters or receiving a terminal RPC error must allow a fresh
// subscribe on the same connection. A failed call must leave no listener.
func TestScriptHashSubscriptionRetryAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests int
		client := retryClient(t, func(net.Conn, string) *jsonrpctypes.Response {
			requests++
			switch requests {
			case 1:
				return nil
			case 2:
				rejected := json.RawMessage(`{"code":1,"message":"rejected"}`)
				return &jsonrpctypes.Response{Error: &rejected}
			default:
				return &jsonrpctypes.Response{Result: test.ToResult("ok")}
			}
		})
		type event struct {
			status string
			err    error
		}
		events := make(chan event, 6)
		subscribe := func(ctx context.Context) {
			client.ScriptHashSubscribe(ctx, "hash", func(status string, err error) {
				events <- event{status, err}
			})
		}
		ctx, cancel := context.WithCancel(t.Context())
		subscribe(ctx)
		synctest.Wait()
		cancel()
		require.ErrorIs(t, (<-events).err, context.Canceled)
		subscribe(t.Context())
		require.EqualError(t, (<-events).err, "rejected")
		subscribe(t.Context())
		require.Equal(t, event{status: "ok"}, <-events)
		client.onNotification("blockchain.scripthash.subscribe", test.ToResult([]string{"hash", "changed"}))
		synctest.Wait()
		require.Equal(t, 3, requests)
		require.Len(t, events, 1)
		require.Equal(t, event{status: "changed"}, <-events)
	})
}

// Tests that the script hash subscription method response can fail.
func (s *clientTestsuite) TestScriptHashSubscribeFailMethod() {
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.scripthash.subscribe", request.Method)
		// Invalid method response.
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			// Invalid result, must be a string.
			Result: test.ToResult(123),
		}
	})

	ch := make(chan struct{})
	s.client.ScriptHashSubscribe(context.Background(), "hash", func(status string, err error) {
		require.Error(s.T(), err)
		close(ch)
	})
	select {
	case <-ch:
	case <-time.After(time.Second):
		require.Fail(s.T(), "timeout")
	}
}

// Tests that the script hash subscription notification can fail.
func (s *clientTestsuite) TestScriptHashSubscribeFailNotification() {
	numNotifications := 1000
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.scripthash.subscribe", request.Method)
		scriptHashHex := request.Params[0].(string)
		// Send a few invalid notifications.
		go func() {
			for i := 0; i < numNotifications; i++ {
				test.Write(s.T(), conn, &jsonrpctypes.Response{
					JSONRPC: jsonrpctypes.JSONRPC,
					Method:  &request.Method,
					// Invalid params, status must be a string.
					Params: test.ToResult([]interface{}{scriptHashHex, 123}),
				})
			}
		}()
		// Valid method response.
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult("status"),
		}
	})

	errCh := make(chan error)
	s.client.SetOnError(func(err error) {
		errCh <- err
	})

	ch := make(chan struct{})
	var counter atomic.Uint32
	s.client.ScriptHashSubscribe(context.Background(), "hash", func(status string, err error) {
		require.NoError(s.T(), err)
		switch counter.Add(1) {
		case 1:
			close(ch)
		default:
			require.Fail(s.T(), "too many notifications")
		}
	})

	select {
	case <-ch:
	case <-time.After(time.Second):
		require.Fail(s.T(), "timeout")
	}

	for i := 0; i < numNotifications; i++ {
		select {
		case err := <-errCh:
			require.Error(s.T(), err)
		case <-time.After(time.Second):
			require.Fail(s.T(), "timeout")
		}
	}
}

func (s *clientTestsuite) TestEstimateFee() {
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.estimatefee", request.Method)
		require.Equal(s.T(), []interface{}{24.}, request.Params)
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(0.0123),
		}
	})
	fee, err := s.client.EstimateFee(context.Background(), 24)
	require.NoError(s.T(), err)
	require.Equal(s.T(), 0.0123, fee)
}

func (s *clientTestsuite) TestEstimateFeeFail() {
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.estimatefee", request.Method)
		require.Equal(s.T(), []interface{}{24.}, request.Params)
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(-1),
		}
	})
	_, err := s.client.EstimateFee(context.Background(), 24)
	require.Error(s.T(), err)
}

func (s *clientTestsuite) TestRelayFee() {
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.relayfee", request.Method)
		require.Equal(s.T(), []interface{}{}, request.Params)
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(0.0123),
		}
	})
	fee, err := s.client.RelayFee(context.Background())
	require.NoError(s.T(), err)
	require.Equal(s.T(), 0.0123, fee)
}

func (s *clientTestsuite) TestTransactionBroadcast() {
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.transaction.broadcast", request.Method)
		require.Equal(s.T(), []interface{}{"rawTxHex"}, request.Params)
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult("txID"),
		}
	})
	txID, err := s.client.TransactionBroadcast(context.Background(), "rawTxHex")
	require.NoError(s.T(), err)
	require.Equal(s.T(), "txID", txID)
}

func (s *clientTestsuite) TestHeaders() {
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.block.headers", request.Method)
		require.Equal(s.T(), []interface{}{0., 10.}, request.Params)
		response := struct {
			Hex   string `json:"hex"`
			Count int    `json:"count"`
			Max   int    `json:"max"`
		}{
			// Ten first block headers of Bitcoin.
			Hex:   "0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a29ab5f49ffff001d1dac2b7c010000006fe28c0ab6f1b372c1a6a246ae63f74f931e8365e15a089c68d6190000000000982051fd1e4ba744bbbe680e1fee14677ba1a3c3540bf7b1cdb606e857233e0e61bc6649ffff001d01e36299010000004860eb18bf1b1620e37e9490fc8a427514416fd75159ab86688e9a8300000000d5fdcc541e25de1c7a5addedf24858b8bb665c9f36ef744ee42c316022c90f9bb0bc6649ffff001d08d2bd6101000000bddd99ccfda39da1b108ce1a5d70038d0a967bacb68b6b63065f626a0000000044f672226090d85db9a9f2fbfe5f0f9609b387af7be5b7fbb7a1767c831c9e995dbe6649ffff001d05e0ed6d010000004944469562ae1c2c74d9a535e00b6f3e40ffbad4f2fda3895501b582000000007a06ea98cd40ba2e3288262b28638cec5337c1456aaf5eedc8e9e5a20f062bdf8cc16649ffff001d2bfee0a90100000085144a84488ea88d221c8bd6c059da090e88f8a2c99690ee55dbba4e00000000e11c48fecdd9e72510ca84f023370c9a38bf91ac5cae88019bee94d24528526344c36649ffff001d1d03e47701000000fc33f596f822a0a1951ffdbf2a897b095636ad871707bf5d3162729b00000000379dfb96a5ea8c81700ea4ac6b97ae9a9312b2d4301a29580e924ee6761a2520adc46649ffff001d189c4c97010000008d778fdc15a2d3fb76b7122a3b5582bea4f21f5a0c693537e7a03130000000003f674005103b42f984169c7d008370967e91920a6a5d64fd51282f75bc73a68af1c66649ffff001d39a59c86010000004494c8cf4154bdcc0720cd4a59d9c9b285e4b146d45f061d2b6c967100000000e3855ed886605b6d4a99d5fa2ef2e9b0b164e63df3c4136bebf2d0dac0f1f7a667c86649ffff001d1c4b566601000000c60ddef1b7618ca2348a46e868afc26e3efc68226c78aa47f8488c4000000000c997a5e56e104102fa209c6a852dd90660a20b2d9c352423edce25857fcd37047fca6649ffff001d28404f53",
			Count: 10,
			Max:   2016,
		}
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(response),
		}
	})
	result, err := s.client.Headers(context.Background(), 0, 10)
	require.NoError(s.T(), err)
	require.Equal(s.T(), 2016, result.Max)

	unhex := func(str string) []byte {
		b, err := hex.DecodeString(str)
		require.NoError(s.T(), err)
		return b
	}
	require.Equal(s.T(),
		[][]byte{
			unhex("0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a29ab5f49ffff001d1dac2b7c"),
			unhex("010000006fe28c0ab6f1b372c1a6a246ae63f74f931e8365e15a089c68d6190000000000982051fd1e4ba744bbbe680e1fee14677ba1a3c3540bf7b1cdb606e857233e0e61bc6649ffff001d01e36299"),
			unhex("010000004860eb18bf1b1620e37e9490fc8a427514416fd75159ab86688e9a8300000000d5fdcc541e25de1c7a5addedf24858b8bb665c9f36ef744ee42c316022c90f9bb0bc6649ffff001d08d2bd61"),
			unhex("01000000bddd99ccfda39da1b108ce1a5d70038d0a967bacb68b6b63065f626a0000000044f672226090d85db9a9f2fbfe5f0f9609b387af7be5b7fbb7a1767c831c9e995dbe6649ffff001d05e0ed6d"),
			unhex("010000004944469562ae1c2c74d9a535e00b6f3e40ffbad4f2fda3895501b582000000007a06ea98cd40ba2e3288262b28638cec5337c1456aaf5eedc8e9e5a20f062bdf8cc16649ffff001d2bfee0a9"),
			unhex("0100000085144a84488ea88d221c8bd6c059da090e88f8a2c99690ee55dbba4e00000000e11c48fecdd9e72510ca84f023370c9a38bf91ac5cae88019bee94d24528526344c36649ffff001d1d03e477"),
			unhex("01000000fc33f596f822a0a1951ffdbf2a897b095636ad871707bf5d3162729b00000000379dfb96a5ea8c81700ea4ac6b97ae9a9312b2d4301a29580e924ee6761a2520adc46649ffff001d189c4c97"),
			unhex("010000008d778fdc15a2d3fb76b7122a3b5582bea4f21f5a0c693537e7a03130000000003f674005103b42f984169c7d008370967e91920a6a5d64fd51282f75bc73a68af1c66649ffff001d39a59c86"),
			unhex("010000004494c8cf4154bdcc0720cd4a59d9c9b285e4b146d45f061d2b6c967100000000e3855ed886605b6d4a99d5fa2ef2e9b0b164e63df3c4136bebf2d0dac0f1f7a667c86649ffff001d1c4b5666"),
			unhex("01000000c60ddef1b7618ca2348a46e868afc26e3efc68226c78aa47f8488c4000000000c997a5e56e104102fa209c6a852dd90660a20b2d9c352423edce25857fcd37047fca6649ffff001d28404f53"),
		},
		result.Headers)
}

// Response hex does not divide into 80 byte headers.
func (s *clientTestsuite) TestHeadersFailUnevenBytes() {
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.block.headers", request.Method)
		require.Equal(s.T(), []interface{}{0., 10.}, request.Params)
		response := struct {
			Hex   string `json:"hex"`
			Count int    `json:"count"`
			Max   int    `json:"max"`
		}{
			Hex:   "0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a29ab5f49ffff001d1dac2b7caabbcc",
			Count: 10,
			Max:   2016,
		}
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(response),
		}
	})
	_, err := s.client.Headers(context.Background(), 0, 10)
	require.Error(s.T(), err)
}

// Response hex does not contain `count` headers.
func (s *clientTestsuite) TestHeadersFailIncorrectNumber() {
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.block.headers", request.Method)
		require.Equal(s.T(), []interface{}{0., 10.}, request.Params)
		response := struct {
			Hex   string `json:"hex"`
			Count int    `json:"count"`
			Max   int    `json:"max"`
		}{
			Hex:   "0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a29ab5f49ffff001d1dac2b7c",
			Count: 10,
			Max:   2016,
		}
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(response),
		}
	})
	_, err := s.client.Headers(context.Background(), 0, 10)
	require.Error(s.T(), err)
}

func (s *clientTestsuite) TestGetMerkle() {
	txHashHex := "93cb4509402d1c1363dceb1953d8ff6763d0ca9e08d336958df22be9c3a5ca1c"
	height := 764978
	expectedMerkle := []string{
		"f0df2796114c3347e59d2d30d4183360562922e13a7f3f2069cd789f032e07ad",
		"672f847bebfeeeb6706486e92a92c106a5a4ab15adc7caa668017630ae0653d0",
		"4248250df74772b46c2a7216c37ba8e3dc68382b3ff5d9c8e67881bded572c00",
		"936592e882855fee5287e93e9179e8210b17591a2cc8037ef65aaad0343392fa",
		"40153ec9d71707cf5efedee620e0b347da66ab30512fc75648565022a4a924df",
		"a17073e1b29956fb67abbc7012a2a0c5f0da6558e7daf660e46d4ac27139f989",
		"d7ff8fd1cabec8f335e797a3b9d20677b610aaeb8134f46ffdff274e37e69686",
		"70abbdf47d040f4cf19d5a917513a51bc9bad51b44968a806be296b6f1fe908a",
		"5489b496f5fee59386164a98edb6d1b7068bc8d1e425f31d0b2869006af81cf8",
		"9840243ab143864e6b09689a3a2c369fd4f226821c4fac3b708e5eac2eb236ff",
		"6108c29b45a12473b4dff4757ea7b2ebdacdc9b73c9a75cfa7d439e6f0713427",
	}
	s.server.OnRequest.Set(func(conn net.Conn, request *jsonrpctypes.Request) *jsonrpctypes.Response {
		require.Equal(s.T(), "blockchain.transaction.get_merkle", request.Method)
		require.Equal(s.T(), []interface{}{txHashHex, float64(height)}, request.Params)
		response := struct {
			Merkle      []string `json:"merkle"`
			Pos         int      `json:"pos"`
			BlockHeight int      `json:"block_height"`
		}{
			Merkle:      expectedMerkle,
			Pos:         1,
			BlockHeight: height,
		}
		return &jsonrpctypes.Response{
			JSONRPC: jsonrpctypes.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult(response),
		}
	})
	merkle, err := s.client.GetMerkle(context.Background(), txHashHex, height)
	require.NoError(s.T(), err)
	require.Equal(s.T(), expectedMerkle, merkle.Merkle)
	require.Equal(s.T(), 1, merkle.Pos)
}
