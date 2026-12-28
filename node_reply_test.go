package qubic

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/qubic/go-node-connector/v2/types"
	"github.com/stretchr/testify/require"
)

// segmentDelay separates two writes of the fake node, so that the client reads
// them as separate pieces.
const segmentDelay = 50 * time.Millisecond

func nodePacket(t *testing.T, typ uint8, payload any) []byte {
	t.Helper()

	body, err := serializeBinary(payload)
	require.NoError(t, err)

	header := types.RequestResponseHeader{Type: typ, DejaVu: 1}
	header.SetSize(uint32(8 + len(body)))
	head, err := serializeBinary(header)
	require.NoError(t, err)

	return append(head, body...)
}

// startFakeNode accepts one connection, sends greeting, and then answers each
// request with the next reply, written segment by segment.
func startFakeNode(t *testing.T, greeting []byte, replies ...[][]byte) (host, port string) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	done, stop := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		_, _ = conn.Write(greeting)
		for _, reply := range replies {
			if err := readRequest(conn); err != nil {
				return
			}
			for _, segment := range reply {
				if _, err := conn.Write(segment); err != nil {
					return
				}
				time.Sleep(segmentDelay)
			}
		}
		<-stop // keep the connection open until the test ends
	}()
	t.Cleanup(func() {
		close(stop)
		listener.Close()
		<-done
	})

	host, port, err = net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	return host, port
}

func readRequest(conn net.Conn) error {
	var header types.RequestResponseHeader
	if err := binary.Read(conn, binary.LittleEndian, &header); err != nil {
		return err
	}
	_, err := io.CopyN(io.Discard, conn, int64(header.GetSize())-8)

	return err
}

func connect(t *testing.T, host, port string, opts ...Option) *Client {
	t.Helper()

	client, err := NewClient(t.Context(), host, port, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	return client
}

var (
	fakePeers    = [4][4]byte{{1, 2, 3, 4}, {5, 6, 7, 8}}
	fakeTickInfo = types.TickInfo{TickDuration: 7, Epoch: 200, Tick: 4242, InitialTick: 4000}
)

// Every packet of a normal session arrives in two segments.
func TestClient_splitPackets(t *testing.T) {
	peers := nodePacket(t, types.ExchangePublicPeers, fakePeers)
	tickInfo := nodePacket(t, types.CurrentTickInfoResponse, fakeTickInfo)
	split := [][]byte{tickInfo[:10], tickInfo[10:]}

	host, port := startFakeNode(t, peers, split, split, split)
	client := connect(t, host, port)
	require.Equal(t, types.PublicPeers{"1.2.3.4", "5.6.7.8"}, client.Peers)

	for range 2 {
		got, err := client.GetTickInfo(t.Context())
		require.NoError(t, err)
		require.Equal(t, fakeTickInfo, got)
	}
}

func TestClient_zeroPaddingBeforeReply(t *testing.T) {
	padding := make([]byte, 16)
	peers := nodePacket(t, types.ExchangePublicPeers, fakePeers)
	tickInfo := nodePacket(t, types.CurrentTickInfoResponse, fakeTickInfo)

	t.Run("with peers", func(t *testing.T) {
		reply := [][]byte{padding, tickInfo}
		host, port := startFakeNode(t, bytes.Join([][]byte{padding, peers}, nil), reply, reply)
		client := connect(t, host, port)
		require.Equal(t, types.PublicPeers{"1.2.3.4", "5.6.7.8"}, client.Peers)

		got, err := client.GetTickInfo(t.Context())
		require.NoError(t, err)
		require.Equal(t, fakeTickInfo, got)
	})

	t.Run("without peers", func(t *testing.T) {
		host, port := startFakeNode(t, padding, [][]byte{tickInfo})
		client := connect(t, host, port, WithoutPeers())

		got, err := client.GetTickInfo(t.Context())
		require.NoError(t, err)
		require.Equal(t, fakeTickInfo, got)
	})
}

func TestClient_GetComputors_skipsSplitPacket(t *testing.T) {
	want := types.Computors{Epoch: 200, PubKeys: [types.NumberOfComputors][32]byte{{0xAB}}}
	computors := nodePacket(t, types.BroadcastComputors, want)

	for name, fill := range map[string]byte{"zero payload": 0, "other payload": 0xFF} {
		t.Run(name, func(t *testing.T) {
			skipped := nodePacket(t, types.BroadcastFutureTickData, bytes.Repeat([]byte{fill}, 100_000))
			// the second segment also holds the reply, so reading too much fails as well
			rest := append(skipped[1000:], computors...)
			host, port := startFakeNode(t, nil, [][]byte{skipped[:1000], rest})
			client := connect(t, host, port, WithoutPeers())

			got, err := client.GetComputors(t.Context())
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestClient_rejectsInvalidReplies(t *testing.T) {
	undersized := []byte{4, 0, 0, types.ExchangePublicPeers, 1, 0, 0, 0}

	t.Run("undersized packet", func(t *testing.T) {
		host, port := startFakeNode(t, nil, [][]byte{undersized})
		client := connect(t, host, port, WithoutPeers())

		_, err := client.GetTickInfo(t.Context())
		require.ErrorContains(t, err, "invalid packet size 4")
	})

	t.Run("undersized packet after peers", func(t *testing.T) {
		host, port := startFakeNode(t, nodePacket(t, types.ExchangePublicPeers, fakePeers), [][]byte{undersized})

		_, err := NewClient(t.Context(), host, port)
		require.ErrorContains(t, err, "invalid packet size 4")
	})

	t.Run("too many transactions", func(t *testing.T) {
		payload := make([]byte, 12+(types.NumberOfTransactionsPerTick+7)/8)
		binary.LittleEndian.PutUint32(payload[8:], types.NumberOfTransactionsPerTick+1)
		host, port := startFakeNode(t, nil, [][]byte{nodePacket(t, types.TxStatusResponse, payload)})
		client := connect(t, host, port, WithoutPeers())

		_, err := client.GetTxStatus(t.Context(), 4242)
		require.ErrorContains(t, err, "invalid tx count 4097")
	})
}
