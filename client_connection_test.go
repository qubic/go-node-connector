package qubic

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/qubic/go-node-connector/v2/types"
	"github.com/stretchr/testify/require"
)

// pipeClient returns a client and the node's end of its connection.
func pipeClient(t *testing.T) (*Client, net.Conn) {
	t.Helper()

	clientConn, nodeConn := net.Pipe()
	t.Cleanup(func() {
		clientConn.Close()
		nodeConn.Close()
	})
	require.NoError(t, nodeConn.SetDeadline(time.Now().Add(10*time.Second)))

	client, err := NewClientWithConn(t.Context(), clientConn)
	require.NoError(t, err)

	return client, nodeConn
}

// requireClosedByClient fails unless the client closed the connection.
func requireClosedByClient(t *testing.T, nodeConn net.Conn) {
	t.Helper()

	_, err := io.Copy(io.Discard, nodeConn)
	require.NoError(t, err, "the connection is still open")
}

func TestNewClient_closesConnectionWhenPeersFail(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_, _ = conn.Write(nodePacket(t, types.EndResponse, nil))
		accepted <- conn
	}()

	host, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	_, err = NewClient(t.Context(), host, port)
	require.ErrorContains(t, err, "getting Peers")

	nodeConn := <-accepted
	defer nodeConn.Close()
	require.NoError(t, nodeConn.SetReadDeadline(time.Now().Add(2*time.Second)))
	requireClosedByClient(t, nodeConn)
}

// A reply that arrives after its request timed out must not be taken for the
// reply to the next request.
func TestClient_closesConnectionAfterFailedRequest(t *testing.T) {
	requests := map[string]func(ctx context.Context, client *Client) error{
		"request": func(ctx context.Context, client *Client) error {
			_, err := client.GetTickInfo(ctx)
			return err
		},
		"smart contract request": func(ctx context.Context, client *Client) error {
			_, err := client.QuerySmartContract(ctx, RequestContractFunction{}, nil)
			return err
		},
	}

	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			// the empty segment delays the reply
			late := [][]byte{nil, nodePacket(t, types.CurrentTickInfoResponse, fakeTickInfo)}
			host, port := startFakeNode(t, nil, late)
			client := connect(t, host, port, WithoutPeers())

			ctx, cancel := context.WithTimeout(t.Context(), segmentDelay/5)
			defer cancel()
			require.ErrorIs(t, request(ctx, client), os.ErrDeadlineExceeded)

			time.Sleep(2 * segmentDelay)
			_, err := client.GetTickInfo(t.Context())
			require.ErrorIs(t, err, net.ErrClosed)
		})
	}
}

func TestClient_keepsConnectionWhenNothingWasSent(t *testing.T) {
	client, nodeConn := pipeClient(t)
	go func() {
		if readRequest(nodeConn) == nil {
			_, _ = nodeConn.Write(nodePacket(t, types.CurrentTickInfoResponse, fakeTickInfo))
		}
	}()

	_, err := client.GetIdentity(t.Context(), "invalid")
	require.Error(t, err)

	got, err := client.GetTickInfo(t.Context())
	require.NoError(t, err)
	require.Equal(t, fakeTickInfo, got)
}

func TestClient_Close_twice(t *testing.T) {
	host, port := startFakeNode(t, nil)
	client := connect(t, host, port, WithoutPeers())

	require.NoError(t, client.Close())
	require.NoError(t, client.Close())
}

func TestPool_Put_dropsClosedClient(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	greeting := append(nodePacket(t, types.ExchangePublicPeers, fakePeers),
		nodePacket(t, types.CurrentTickInfoResponse, fakeTickInfo)...)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = conn.Write(greeting)
		}
	}()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	fetcher := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"reliable_nodes":[{"address":"`+host+`"}]}`)
	}))
	defer fetcher.Close()

	// a pool of one: the second Get only works if Put gave the slot back
	pool, err := NewPoolConnection(PoolConfig{MaxCap: 1, MaxIdle: 1, IdleTimeout: time.Minute,
		NodeFetcherUrl: fetcher.URL, NodeFetcherTimeout: 5 * time.Second, NodePort: port})
	require.NoError(t, err)

	first, err := pool.Get()
	require.NoError(t, err)
	require.NoError(t, first.Close())
	require.NoError(t, pool.Put(first))

	second, err := pool.Get()
	require.NoError(t, err)
	require.NotSame(t, first, second)
	require.NoError(t, pool.Put(second))

	third, err := pool.Get()
	require.NoError(t, err)
	require.Same(t, second, third)
	require.NoError(t, pool.Close(third))
}

// answerPrefetch reads nrRequests requests and answers each one with the packets
// that reply returns for its type.
func answerPrefetch(nodeConn net.Conn, nrRequests int, reply func(requestType uint8) [][]byte) {
	var headers []types.RequestResponseHeader
	for range nrRequests {
		var header types.RequestResponseHeader
		if binary.Read(nodeConn, binary.LittleEndian, &header) != nil {
			return
		}
		if _, err := io.CopyN(io.Discard, nodeConn, int64(header.GetSize())-8); err != nil {
			return
		}
		headers = append(headers, header)
	}

	for _, header := range headers {
		for _, packet := range reply(header.Type) {
			packet = bytes.Clone(packet)
			binary.LittleEndian.PutUint32(packet[4:], header.DejaVu)
			if _, err := nodeConn.Write(packet); err != nil {
				return
			}
		}
	}
}

func repeatPacket(packet []byte, count int) [][]byte {
	packets := make([][]byte, count)
	for i := range packets {
		packets[i] = packet
	}

	return packets
}

func TestClient_PrefetchTicks_limitsReplySize(t *testing.T) {
	const maxInputSize = 1024
	tx := types.Transaction{InputSize: maxInputSize, Input: make([]byte, maxInputSize), Signature: [64]byte{1}}
	txBytes, err := tx.MarshallBinary()
	require.NoError(t, err)

	end := nodePacket(t, types.EndResponse, nil)
	vote := nodePacket(t, types.QuorumTickResponse, types.QuorumTickVote{Tick: 4242})
	transaction := nodePacket(t, types.BroadcastTransaction, txBytes)

	// the largest replies that a node can send for one tick
	fullReplies := func() map[uint8][][]byte {
		return map[uint8][][]byte{
			types.SystemInfoRequest:       {nodePacket(t, types.SystemInfoResponse, types.SystemInfo{Epoch: 200})},
			types.CurrentTickInfoRequest:  {nodePacket(t, types.CurrentTickInfoResponse, fakeTickInfo)},
			types.QuorumTickRequest:       append(repeatPacket(vote, types.NumberOfComputors), end),
			types.TickDataRequest:         {nodePacket(t, types.BroadcastFutureTickData, types.TickData{Tick: 4242})},
			types.TickTransactionsRequest: append(repeatPacket(transaction, types.NumberOfTransactionsPerTick), end),
		}
	}
	prefetch := func(t *testing.T, replies map[uint8][][]byte) (PrefetchResult, net.Conn, error) {
		client, nodeConn := pipeClient(t)
		go answerPrefetch(nodeConn, len(replies), func(requestType uint8) [][]byte { return replies[requestType] })
		result, err := client.PrefetchTicks(t.Context(), 4242, 1)

		return result, nodeConn, err
	}

	t.Run("full tick", func(t *testing.T) {
		result, _, err := prefetch(t, fullReplies())
		require.NoError(t, err)
		require.Equal(t, fakeTickInfo, result.TickInfo)
		require.EqualValues(t, 4242, result.Ticks[0].TickData.Tick)
		require.Len(t, result.Ticks[0].QuorumVotes, types.NumberOfComputors)
		require.Len(t, result.Ticks[0].Transactions, types.NumberOfTransactionsPerTick)
	})

	tooLarge := map[string]struct {
		requestType uint8
		reply       [][]byte
	}{
		"votes":        {types.QuorumTickRequest, repeatPacket(vote, types.NumberOfComputors+1)},
		"transactions": {types.TickTransactionsRequest, repeatPacket(transaction, types.NumberOfTransactionsPerTick+1)},
		"tick data":    {types.TickDataRequest, [][]byte{nodePacket(t, types.BroadcastFutureTickData, make([]byte, 2<<20))}},
	}
	for name, test := range tooLarge {
		t.Run("too large "+name, func(t *testing.T) {
			replies := fullReplies()
			replies[test.requestType] = test.reply
			_, nodeConn, err := prefetch(t, replies)
			require.ErrorContains(t, err, "is larger than")
			requireClosedByClient(t, nodeConn)
		})
	}
}

func TestClient_PrefetchTicks_skipsPeersPackets(t *testing.T) {
	client, nodeConn := pipeClient(t)
	peers := nodePacket(t, types.ExchangePublicPeers, make([]byte, 2<<20))
	end := nodePacket(t, types.EndResponse, nil)
	replies := map[uint8][][]byte{
		types.SystemInfoRequest:       {peers, nodePacket(t, types.SystemInfoResponse, types.SystemInfo{Epoch: 200})},
		types.CurrentTickInfoRequest:  {peers, nodePacket(t, types.CurrentTickInfoResponse, fakeTickInfo)},
		types.QuorumTickRequest:       {end},
		types.TickDataRequest:         {end, end}, // the second one belongs to an answered request
		types.TickTransactionsRequest: {end},
	}
	go answerPrefetch(nodeConn, len(replies), func(requestType uint8) [][]byte { return replies[requestType] })

	result, err := client.PrefetchTicks(t.Context(), 4242, 1)
	require.NoError(t, err)
	require.EqualValues(t, 200, result.SystemInfo.Epoch)
	require.Equal(t, fakeTickInfo, result.TickInfo)
}
