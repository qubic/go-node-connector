package types

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

type readerUnmarshaler interface {
	UnmarshallFromReader(r io.Reader) error
}

func packet(typ uint8, payload []byte) []byte {
	var header RequestResponseHeader
	header.SetSize(uint32(binary.Size(header) + len(payload)))
	header.Type = typ
	header.DejaVu = 0x04030201

	return append(toBinary(header), payload...)
}

func toBinary(data any) []byte {
	var buf bytes.Buffer
	if err := binary.Write(&buf, binary.LittleEndian, data); err != nil {
		panic(err)
	}

	return buf.Bytes()
}

func join(parts ...[]byte) []byte {
	return bytes.Join(parts, nil)
}

// readModes delivers the same bytes in one piece, or split over many reads.
var readModes = map[string]func([]byte) io.Reader{
	"whole": func(b []byte) io.Reader { return bytes.NewReader(b) },
	"split": func(b []byte) io.Reader { return iotest.OneByteReader(bytes.NewReader(b)) },
}

var (
	testTickInfo  = TickInfo{TickDuration: 7, Epoch: 200, Tick: 4242, InitialTick: 4000}
	testComputors = Computors{Epoch: 200, PubKeys: [NumberOfComputors][32]byte{{0xAB}}, Signature: [SignatureSize]byte{0xCD}}
	testPeers     = PublicPeers{"1.2.3.4", "5.6.7.8", "9.9.9.9"}

	tickInfoPacket  = packet(CurrentTickInfoResponse, toBinary(testTickInfo))
	computorsPacket = packet(BroadcastComputors, toBinary(testComputors))
	peersPacket     = packet(ExchangePublicPeers, []byte{1, 2, 3, 4, 5, 6, 7, 8, 0, 0, 0, 0, 9, 9, 9, 9})
)

func TestUnmarshallFromReader_validReplies(t *testing.T) {
	bigPayload := bytes.Repeat([]byte{0xFF}, 100_000)
	padding := make([]byte, 16)

	tests := []struct {
		name  string
		input []byte
		dest  readerUnmarshaler
		want  readerUnmarshaler
	}{
		{"tick info", tickInfoPacket, &TickInfo{}, &testTickInfo},
		{"tick info after peers", join(peersPacket, tickInfoPacket), &TickInfo{}, &testTickInfo},
		{"tick info after big packet", join(packet(ExchangePublicPeers, bigPayload), tickInfoPacket), &TickInfo{}, &testTickInfo},
		{"tick info after empty packet", join(packet(ExchangePublicPeers, nil), tickInfoPacket), &TickInfo{}, &testTickInfo},
		{"tick info after padding", join(padding, tickInfoPacket), &TickInfo{}, &testTickInfo},
		{"tick info after most padding allowed", join(make([]byte, maxZeroPadding), tickInfoPacket), &TickInfo{}, &testTickInfo},
		{"tick info after padding and peers", join(padding, peersPacket, padding, tickInfoPacket), &TickInfo{}, &testTickInfo},

		{"computors", computorsPacket, &Computors{}, &testComputors},
		{"computors after big packet", join(packet(BroadcastTransaction, bigPayload), computorsPacket), &Computors{}, &testComputors},
		{"computors after big zero packet", join(packet(BroadcastFutureTickData, make([]byte, 100_000)), computorsPacket), &Computors{}, &testComputors},
		{"computors after empty packet", join(packet(ComputorsRequest, nil), computorsPacket), &Computors{}, &testComputors},
		{"computors after padding", join(padding, computorsPacket), &Computors{}, &testComputors},

		{"peers", join(peersPacket, tickInfoPacket), &PublicPeers{}, &testPeers},
		{"peers before big packet", join(peersPacket, packet(BroadcastTransaction, bigPayload)), &PublicPeers{}, &testPeers},
		{"peers before empty packet", join(peersPacket, packet(ComputorsRequest, nil)), &PublicPeers{}, &testPeers},
		{"peers with padding", join(padding, peersPacket, padding, tickInfoPacket), &PublicPeers{}, &testPeers},

		{"contract data", packet(ContractFunctionResponse, []byte{9, 8, 7}), &SmartContractData{}, &SmartContractData{Data: []byte{9, 8, 7}}},
		{"empty contract data", packet(ContractFunctionResponse, nil), &SmartContractData{}, &SmartContractData{Data: []byte{}}},
		{"no contract data", packet(EndResponse, nil), &SmartContractData{}, &SmartContractData{}},
	}

	// a following packet shows that each reply is read up to its end and no further
	next := packet(EndResponse, nil)

	for _, tt := range tests {
		for mode, newReader := range readModes {
			t.Run(tt.name+"/"+mode, func(t *testing.T) {
				resetDest(tt.dest)
				r := newReader(join(tt.input, next))

				require.NoError(t, tt.dest.UnmarshallFromReader(r))
				require.Equal(t, tt.want, tt.dest)

				rest, err := io.ReadAll(r)
				require.NoError(t, err)
				require.Equal(t, next, rest)
			})
		}
	}
}

func resetDest(dest readerUnmarshaler) {
	switch d := dest.(type) {
	case *TickInfo:
		*d = TickInfo{}
	case *Computors:
		*d = Computors{}
	case *PublicPeers:
		*d = PublicPeers{}
	case *SmartContractData:
		*d = SmartContractData{}
	default:
		panic(fmt.Sprintf("unexpected type %T", dest))
	}
}

func TestUnmarshallFromReader_rejectsSizeBelowHeaderSize(t *testing.T) {
	tests := []struct {
		name   string
		prefix []byte
		typ    uint8
		dest   func() readerUnmarshaler
	}{
		{"tick info skipped packet", nil, ExchangePublicPeers, func() readerUnmarshaler { return &TickInfo{} }},
		{"tick info", nil, CurrentTickInfoResponse, func() readerUnmarshaler { return &TickInfo{} }},
		{"computors skipped packet", nil, BroadcastTransaction, func() readerUnmarshaler { return &Computors{} }},
		{"computors", nil, BroadcastComputors, func() readerUnmarshaler { return &Computors{} }},
		{"peers", nil, ExchangePublicPeers, func() readerUnmarshaler { return &PublicPeers{} }},
		{"packet after peers", peersPacket, CurrentTickInfoResponse, func() readerUnmarshaler { return &PublicPeers{} }},
		{"contract data", nil, ContractFunctionResponse, func() readerUnmarshaler { return &SmartContractData{} }},
	}

	for _, tt := range tests {
		for size := uint32(0); size < 8; size++ {
			t.Run(fmt.Sprintf("%s/size %d", tt.name, size), func(t *testing.T) {
				header := RequestResponseHeader{Type: tt.typ, DejaVu: 1}
				header.SetSize(size)
				input := join(tt.prefix, toBinary(header), make([]byte, 100))

				err := tt.dest().UnmarshallFromReader(bytes.NewReader(input))
				require.ErrorContains(t, err, fmt.Sprintf("invalid packet size %d", size))
			})
		}
	}
}

func TestUnmarshallFromReader_truncatedSkippedPacket(t *testing.T) {
	skipped := packet(ExchangePublicPeers, make([]byte, 100))
	truncated := skipped[:len(skipped)-1]

	require.ErrorIs(t, new(TickInfo).UnmarshallFromReader(bytes.NewReader(truncated)), io.ErrUnexpectedEOF)
	require.ErrorIs(t, new(Computors).UnmarshallFromReader(bytes.NewReader(truncated)), io.ErrUnexpectedEOF)
	require.ErrorIs(t, new(PublicPeers).UnmarshallFromReader(bytes.NewReader(join(peersPacket, truncated))), io.ErrUnexpectedEOF)
}

// zeroReader never runs out of zeros, but fails once far more was read than allowed.
type zeroReader struct {
	read int
}

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.read > 4*maxZeroPadding {
		return 0, fmt.Errorf("still reading after %d zero bytes", z.read)
	}
	clear(p)
	z.read += len(p)

	return len(p), nil
}

func TestUnmarshallFromReader_endlessZeros(t *testing.T) {
	require.ErrorIs(t, new(TickInfo).UnmarshallFromReader(&zeroReader{}), errTooMuchZeroPadding)
	require.ErrorIs(t, new(Computors).UnmarshallFromReader(&zeroReader{}), errTooMuchZeroPadding)
	require.ErrorIs(t, new(PublicPeers).UnmarshallFromReader(&zeroReader{}), errTooMuchZeroPadding)

	afterPeers := io.MultiReader(bytes.NewReader(peersPacket), &zeroReader{})
	require.ErrorIs(t, new(PublicPeers).UnmarshallFromReader(afterPeers), errTooMuchZeroPadding)
}

func TestUnmarshallFromReader_moreThanAllowedPadding(t *testing.T) {
	padding := make([]byte, maxZeroPadding+8)

	require.ErrorIs(t, new(TickInfo).UnmarshallFromReader(bytes.NewReader(join(padding, tickInfoPacket))), errTooMuchZeroPadding)
	require.ErrorIs(t, new(Computors).UnmarshallFromReader(bytes.NewReader(join(padding, computorsPacket))), errTooMuchZeroPadding)
}

func txStatusPacket(txCount uint32, digests [][32]byte) []byte {
	payload := join(
		toBinary([]uint32{4300, 4242, txCount}),
		bytes.Repeat([]byte{0x01}, (NumberOfTransactionsPerTick+7)/8),
		toBinary(digests),
	)

	return packet(TxStatusResponse, payload)
}

func TestTransactionStatus_UnmarshallFromReader(t *testing.T) {
	for _, count := range []int{0, 1, NumberOfTransactionsPerTick} {
		for mode, newReader := range readModes {
			t.Run(fmt.Sprintf("%d transactions/%s", count, mode), func(t *testing.T) {
				digests := make([][32]byte, count)
				for i := range digests {
					binary.LittleEndian.PutUint32(digests[i][:], uint32(i+1))
				}

				var status TransactionStatus
				err := status.UnmarshallFromReader(newReader(txStatusPacket(uint32(count), digests)))
				require.NoError(t, err)
				require.Equal(t, uint32(4300), status.CurrentTickOfNode)
				require.Equal(t, uint32(4242), status.Tick)
				require.Equal(t, uint32(count), status.TxCount)
				require.Equal(t, byte(0x01), status.MoneyFlew[len(status.MoneyFlew)-1])
				require.Equal(t, digests, status.TransactionDigests)
			})
		}
	}
}

func TestTransactionStatus_UnmarshallFromReader_rejectsTooManyTransactions(t *testing.T) {
	const count = NumberOfTransactionsPerTick + 1

	var status TransactionStatus
	err := status.UnmarshallFromReader(bytes.NewReader(txStatusPacket(count, make([][32]byte, count))))
	require.ErrorContains(t, err, "invalid tx count 4097")
	require.Nil(t, status.TransactionDigests)
}
