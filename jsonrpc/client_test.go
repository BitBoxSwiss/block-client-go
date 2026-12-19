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

package jsonrpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/BitBoxSwiss/block-client-go/jsonrpc/test"
	"github.com/BitBoxSwiss/block-client-go/jsonrpc/types"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type testSuite struct {
	suite.Suite

	server *test.Server
	dial   func() (net.Conn, error)
}

func (s *testSuite) SetupTest() {
	s.server = test.NewServer(s.T())
	s.dial = func() (net.Conn, error) {
		return net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", s.server.Port), time.Second)
	}
}

func (s *testSuite) TearDownTest() {
	s.server.Close()
}

func TestSuite(t *testing.T) {
	suite.Run(t, &testSuite{})
}

func (s *testSuite) TestConnectFail() {
	// We launch a server so we are sure that the port we try to connect to is unused and not
	// listened on.
	s.server.Close()
	_, err := Connect(&Options{
		Dial: s.dial,
	})
	require.Error(s.T(), err)
}

func (s *testSuite) TestMethodSync() {
	client, err := Connect(&Options{
		Dial: s.dial,
	})
	require.NoError(s.T(), err)
	s.server.OnRequest.Set(func(conn net.Conn, req *types.Request) *types.Response {
		require.Equal(s.T(), "method", req.Method)
		require.Equal(s.T(), []interface{}{"param1", 42.}, req.Params)
		return &types.Response{
			JSONRPC: types.JSONRPC,
			ID:      &req.ID,
			Result:  test.ToResult("response"),
		}
	})

	var response string
	err = client.MethodBlocking(
		context.Background(),
		&response,
		"method", "param1", 42.)
	require.NoError(s.T(), err)
	require.Equal(s.T(), "response", response)
	require.Empty(s.T(), client.pendingRequests)
}

func (s *testSuite) TestMethodConcurrentWritesSerialized() {
	s.server.OnRequest.Set(func(conn net.Conn, req *types.Request) *types.Response {
		return &types.Response{
			JSONRPC: types.JSONRPC,
			ID:      &req.ID,
			Result:  test.ToResult(req.ID),
		}
	})

	var conn *concurrentWriteDetectingConn
	client, err := Connect(&Options{
		Dial: func() (net.Conn, error) {
			netConn, err := s.dial()
			if err != nil {
				return nil, err
			}
			conn = newConcurrentWriteDetectingConn(netConn)
			return conn, nil
		},
	})
	require.NoError(s.T(), err)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const numRequests = 32
	start := make(chan struct{})
	errs := make(chan error, numRequests)
	var wg sync.WaitGroup
	for i := 0; i < numRequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var response int
			errs <- client.MethodBlocking(ctx, &response, "method")
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(s.T(), err)
	}
	require.Zero(s.T(), conn.concurrentWrites())
}

// Server returns an error nested in a `{ message: ...}` object.
func (s *testSuite) TestMethodBlockingNestedErrByServer() {
	client, err := Connect(&Options{
		Dial: s.dial,
	})
	require.NoError(s.T(), err)
	s.server.OnRequest.Set(func(conn net.Conn, req *types.Request) *types.Response {
		errJSONBytes, err := json.Marshal(map[string]string{
			"message": "some error",
		})
		errJSONBytesRaw := json.RawMessage(errJSONBytes)
		require.NoError(s.T(), err)
		return &types.Response{
			JSONRPC: types.JSONRPC,
			ID:      &req.ID,
			Error:   &errJSONBytesRaw,
		}
	})

	var response string
	err = client.MethodBlocking(
		context.Background(),
		&response,
		"method", "param1", 42.)
	require.EqualError(s.T(), err, "some error")
}

// Server returns a error not nested in a `{ message: ... }` object, but as a direct string.
func (s *testSuite) TestMethodBlockingUnnestedErrorByServer() {
	client, err := Connect(&Options{
		Dial: s.dial,
	})
	require.NoError(s.T(), err)
	s.server.OnRequest.Set(func(conn net.Conn, req *types.Request) *types.Response {
		errJSONBytesRaw := json.RawMessage(`"not a valid error object"`)
		return &types.Response{
			JSONRPC: types.JSONRPC,
			ID:      &req.ID,
			Error:   &errJSONBytesRaw,
		}
	})

	var response string
	err = client.MethodBlocking(
		context.Background(),
		&response,
		"method", "param1", 42.)
	require.Error(s.T(), err)
	require.Equal(s.T(), "not a valid error object", err.Error())
}

func (s *testSuite) TestMethodBlockingTimeout() {
	client, err := Connect(&Options{
		Dial: s.dial,
	})
	require.NoError(s.T(), err)
	s.server.OnRequest.Set(func(conn net.Conn, req *types.Request) *types.Response {
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	var response string
	err = client.MethodBlocking(
		ctx,
		&response,
		"method", "param1", "params2")
	require.ErrorIs(s.T(), err, context.DeadlineExceeded)
	require.Empty(s.T(), client.pendingRequests)
}

func (s *testSuite) TestMethodBlockingClientCancelledCTX() {
	client, err := Connect(&Options{
		Dial: s.dial,
	})
	require.NoError(s.T(), err)
	s.server.OnRequest.Set(func(conn net.Conn, req *types.Request) *types.Response {
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var response string
	err = client.MethodBlocking(
		ctx,
		&response,
		"method", "param1", "params2")
	require.ErrorIs(s.T(), err, context.Canceled)
	require.Empty(s.T(), client.pendingRequests)
}

// If cancellation precedes the write lock becoming available, the request
// must never hit the pipe. A write would time out and close the connection.
func TestCanceledQueuedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		client, err := Connect(&Options{Dial: func() (net.Conn, error) { return conn, nil }})
		require.NoError(t, err)
		defer client.Close()

		ctx, cancel := context.WithCancel(t.Context())
		client.writeMu.Lock()
		go func() {
			cancel()
			client.writeMu.Unlock()
		}()
		var response string
		err = client.MethodBlocking(ctx, &response, "method")
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, client.isClosed())
		require.Empty(t, client.pendingRequests)
	})
}

// Hold the second line until the client has closed the socket. The read loop
// will see a complete message and exit without encountering a read error.
type delayedReadConn struct {
	net.Conn
	reads  int
	resume <-chan struct{}
}

func (c *delayedReadConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.reads++
	if c.reads == 2 {
		<-c.resume
	}
	return n, err
}

// A reply before a write failure resolves the request once. Failover must
// still learn about the dead socket even if the read loop exits cleanly.
func TestMethodReplyBeforeWriteError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		resume := make(chan struct{})
		client, err := Connect(&Options{Dial: func() (net.Conn, error) {
			return &delayedReadConn{Conn: conn, resume: resume}, nil
		}})
		require.NoError(t, err)
		defer client.Close()
		failures := make(chan error, 2)
		client.SetOnError(func(err error) { failures <- err })

		done := make(chan error, 1)
		var replies []string
		go func() {
			done <- client.Method(t.Context(), func(response []byte, err error) {
				replies = append(replies, string(response))
			}, "method")
		}()

		// Read just the JSON object, leaving Write blocked on the trailing newline.
		var request types.Request
		require.NoError(t, json.NewDecoder(iotest.OneByteReader(peer)).Decode(&request))
		test.Write(t, peer, &types.Response{
			JSONRPC: types.JSONRPC,
			ID:      &request.ID,
			Result:  test.ToResult("ok"),
		})
		synctest.Wait()
		require.Equal(t, []string{`"ok"`}, replies)
		require.Empty(t, done)

		test.Write(t, peer, &types.Response{JSONRPC: types.JSONRPC, Method: &request.Method})
		require.NoError(t, peer.Close())
		err = <-done
		close(resume)
		synctest.Wait()
		require.NoError(t, err)
		require.True(t, client.isClosed())
		require.Len(t, failures, 1)
		require.ErrorContains(t, <-failures, "failed to write to socket")
		require.Equal(t, []string{`"ok"`}, replies)
	})
}

// A write timeout also interrupts the blocked reader. Only the original
// socket error should reach failover, even if the handler is replaced.
func TestSocketFailureReportedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		client, err := Connect(&Options{Dial: func() (net.Conn, error) { return conn, nil }})
		require.NoError(t, err)
		failures := make(chan error, 3)
		client.SetOnError(func(err error) { failures <- err })
		synctest.Wait()

		var response string
		err = client.MethodBlocking(t.Context(), &response, "method")
		require.ErrorContains(t, err, "failed to write to socket")
		client.SetOnError(func(err error) { failures <- err })
		synctest.Wait()
		require.Len(t, failures, 1)
		require.ErrorIs(t, <-failures, err)
		require.ErrorIs(t, client.Err(), err)
	})
}

// Failover installs its error handler after connecting. A socket failure in
// that gap must still reach the handler, even if the client is already closed.
func TestSetOnErrorAfterSocketFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		client, err := Connect(&Options{Dial: func() (net.Conn, error) { return conn, nil }})
		require.NoError(t, err)
		require.NoError(t, peer.Close())
		synctest.Wait()
		require.True(t, client.isClosed())

		failures := make(chan error, 2)
		client.SetOnError(func(err error) { failures <- err })
		synctest.Wait()
		require.Len(t, failures, 1)
		require.ErrorContains(t, <-failures, "failed to read from socket")
	})
}

// MethodBlocking() on a closed client must return the write error and leave
// no pending callback for a late reply.
func (s *testSuite) TestMethodBlockingClientClosedBefore() {
	client, err := Connect(&Options{
		Dial: s.dial,
	})
	require.NoError(s.T(), err)
	client.Close()
	s.server.OnRequest.Set(func(conn net.Conn, req *types.Request) *types.Response {
		return nil
	})
	var response string
	err = client.MethodBlocking(
		context.Background(),
		&response,
		"method", "param1", "params2")
	require.Error(s.T(), err)
	require.NotErrorIs(s.T(), err, context.Canceled)
	require.Empty(s.T(), client.pendingRequests)
}

// Client closed after sending request while waiting for response.
func (s *testSuite) TestMethodBlockingClientClosedDuring() {
	client, err := Connect(&Options{
		Dial: s.dial,
	})
	require.NoError(s.T(), err)
	s.server.OnRequest.Set(func(conn net.Conn, req *types.Request) *types.Response {
		client.Close()
		return nil
	})
	var response string
	err = client.MethodBlocking(
		context.Background(),
		&response,
		"method", "param1", "params2")
	require.Error(s.T(), err)
}

// server.Closed after the client is connected, before sending request.
func (s *testSuite) TestMethodBlockingServerClosedBefore() {
	client, err := Connect(&Options{
		Dial: s.dial,
	})
	require.NoError(s.T(), err)
	s.server.Close()
	s.server.OnRequest.Set(func(conn net.Conn, req *types.Request) *types.Response {
		return nil
	})
	var response string
	err = client.MethodBlocking(
		context.Background(),
		&response,
		"method", "param1", "params2")
	require.Error(s.T(), err)
}

func (s *testSuite) TestNotification() {
	expectedMethod := "notification-method"
	expectedParams := test.ToResult([]interface{}{"param1", 42})

	s.server.SetOnNewClient(func(conn net.Conn) {
		test.Write(s.T(), conn, &types.Response{
			JSONRPC: types.JSONRPC,
			Method:  &expectedMethod,
			Params:  expectedParams,
		})
	})

	checked := make(chan struct{})
	client, err := Connect(&Options{
		Dial: s.dial,
	})
	require.NoError(s.T(), err)
	client.OnNotification(func(method string, params json.RawMessage) {
		require.Equal(s.T(), expectedMethod, method)
		require.Equal(s.T(), expectedParams, params)
		close(checked)
	})

	select {
	case <-checked:
	case <-time.After(1 * time.Second):
		s.T().Fatal("timeout")
	}
}

type concurrentWriteDetectingConn struct {
	net.Conn

	inWrite chan struct{}
	mu      sync.Mutex
	count   int
}

func newConcurrentWriteDetectingConn(conn net.Conn) *concurrentWriteDetectingConn {
	return &concurrentWriteDetectingConn{
		Conn:    conn,
		inWrite: make(chan struct{}, 1),
	}
}

func (c *concurrentWriteDetectingConn) Write(b []byte) (int, error) {
	select {
	case c.inWrite <- struct{}{}:
		defer func() {
			<-c.inWrite
		}()
	default:
		c.mu.Lock()
		c.count++
		c.mu.Unlock()
		return 0, fmt.Errorf("concurrent write detected")
	}

	time.Sleep(5 * time.Millisecond)
	return c.Conn.Write(b)
}

func (c *concurrentWriteDetectingConn) concurrentWrites() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}
