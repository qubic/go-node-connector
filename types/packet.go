package types

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// maxZeroPadding is the most zero padding, in bytes, that readHeader skips
// before it gives up on finding a packet.
const maxZeroPadding = 64 * 1024

var errTooMuchZeroPadding = errors.New("too much zero padding from node")

// payloadSize returns the number of bytes that follow the header. The size field
// is set by the node and includes the header, so a smaller value is invalid.
func (h *RequestResponseHeader) payloadSize() (uint32, error) {
	size, headerSize := h.GetSize(), uint32(binary.Size(h))
	if size < headerSize {
		return 0, fmt.Errorf("invalid packet size %d from node", size)
	}

	return size - headerSize, nil
}

// readHeader reads the next packet header and checks its size field. All-zero
// headers cannot start a packet, so they are skipped as padding, up to
// maxZeroPadding bytes. Padding that is not a multiple of the header size is not
// recognised, because it can't be told apart from the start of a packet.
func readHeader(r io.Reader) (RequestResponseHeader, error) {
	for skipped := 0; skipped <= maxZeroPadding; {
		var header RequestResponseHeader
		err := binary.Read(r, binary.LittleEndian, &header)
		if err != nil {
			return RequestResponseHeader{}, err
		}

		if header == (RequestResponseHeader{}) {
			skipped += binary.Size(header)
			continue
		}

		_, err = header.payloadSize()
		if err != nil {
			return RequestResponseHeader{}, err
		}

		return header, nil
	}

	return RequestResponseHeader{}, errTooMuchZeroPadding
}

// skipPayload discards the whole payload of a packet, however many reads it takes,
// so that the reader ends up at the start of the next packet.
func skipPayload(r io.Reader, header RequestResponseHeader) error {
	size, err := header.payloadSize()
	if err != nil {
		return err
	}

	_, err = io.CopyN(io.Discard, r, int64(size))
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}

	return err
}
