package selfservice

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makePayload(size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	return payload
}

func TestIPCFrame_RoundTripSizes(t *testing.T) {
	sizes := []int{0, 1, 100, 65535, 65536, 65537, 70000, 1 << 20, 1500000, 5 << 20}
	for _, size := range sizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			payload := makePayload(size)
			var buf bytes.Buffer

			require.NoError(t, writeFrame(&buf, payload))
			got, err := readFrame(&buf)
			require.NoError(t, err)
			assert.Equal(t, payload, got)
		})
	}
}

func TestIPCFrame_MultipleMessages(t *testing.T) {
	var buf bytes.Buffer
	payloads := [][]byte{
		[]byte(`{"action":"get_catalog"}`),
		makePayload(70000),
		makePayload(2 << 20),
		{},
	}
	for _, p := range payloads {
		require.NoError(t, writeFrame(&buf, p))
	}

	for _, want := range payloads {
		got, err := readFrame(&buf)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func TestIPCFrame_RejectsOversizeLength(t *testing.T) {
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], maxFrameSize+1)

	_, err := readFrame(bytes.NewReader(header[:]))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too large")
}

func TestIPCFrame_TruncatedPayload(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, writeFrame(&buf, makePayload(1024)))
	data := buf.Bytes()
	_, err := readFrame(bytes.NewReader(data[:len(data)-10]))
	require.Error(t, err)
}
