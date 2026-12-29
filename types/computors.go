package types

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	SignatureSize     = 64
	NumberOfComputors = 676
)

type Computors struct {
	Epoch     uint16
	PubKeys   [NumberOfComputors][32]byte
	Signature [SignatureSize]byte
}

func (cs *Computors) UnmarshallFromReader(r io.Reader) error {
	for {
		header, err := readHeader(r)
		if err != nil {
			return fmt.Errorf("reading header: %w", err)
		}

		if header.Type != BroadcastComputors {
			err = skipPayload(r, header)
			if err != nil {
				return fmt.Errorf("reading ignored bytes: %w", err)
			}
			continue
		}

		err = binary.Read(r, binary.LittleEndian, cs)
		if err != nil {
			return fmt.Errorf("reading computors from reader: %w", err)
		}

		return nil
	}
}
