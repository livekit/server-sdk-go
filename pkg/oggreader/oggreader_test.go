package oggreader

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

const continuedPacket = 0x01 // header type of a page that starts with the rest of a packet

func TestReadPacket(t *testing.T) {
	small := testPacket(100)
	large := testPacket(1275)
	threePages := testPacket(255*255 + 600)

	tests := []struct {
		name  string
		pages [][]byte
		want  [][]byte
		err   error
	}{
		{
			name:  "several packets in one page",
			pages: [][]byte{oggPage(0, []byte{100, 0, 100}, small, small)},
			want:  [][]byte{small, {}, small},
			err:   io.EOF,
		},
		{
			name: "packet continues on the next page",
			pages: [][]byte{
				oggPage(0, []byte{100, 255, 255}, small, large[:510]),
				oggPage(continuedPacket, []byte{255, 255, 255, 0, 100}, large[510:], small),
			},
			want: [][]byte{small, large, small},
			err:  io.EOF,
		},
		{
			name: "packet spans three pages",
			pages: [][]byte{
				oggPage(0, []byte{255}, threePages[:255]),
				oggPage(continuedPacket, bytes.Repeat([]byte{255}, 255), threePages[255:255*256]),
				oggPage(continuedPacket, []byte{255, 90, 100}, threePages[255*256:], small),
			},
			want: [][]byte{threePages, small},
			err:  io.EOF,
		},
		{
			name:  "packets of 255 and 510 bytes",
			pages: [][]byte{oggPage(0, []byte{255, 0, 255, 255, 0}, large[:255], large[:510])},
			want:  [][]byte{large[:255], large[:510]},
			err:   io.EOF,
		},
		{
			name: "packet of 255 bytes ends on the next page",
			pages: [][]byte{
				oggPage(0, []byte{255}, large[:255]),
				oggPage(continuedPacket, []byte{0, 100}, small),
			},
			want: [][]byte{large[:255], small},
			err:  io.EOF,
		},
		{
			name: "page without segments",
			pages: [][]byte{
				oggPage(0, []byte{255}, large[:255]),
				oggPage(continuedPacket, nil),
				oggPage(continuedPacket, []byte{45}, large[255:300]),
			},
			want: [][]byte{large[:300]},
			err:  io.EOF,
		},
		{
			name: "rest of the packet is missing",
			pages: [][]byte{
				oggPage(0, []byte{100, 255}, small, large[:255]),
				oggPage(0, []byte{100}, small),
			},
			want: [][]byte{small, small},
			err:  io.EOF,
		},
		{
			name: "page in the middle of a packet is missing",
			pages: [][]byte{
				oggPage(0, []byte{100, 255}, small, large[:255]),
				nil,
				oggPage(continuedPacket, []byte{255}, large[510:765]),
				oggPage(continuedPacket, []byte{255, 255, 0, 100}, large[765:], small),
			},
			want: [][]byte{small, small},
			err:  io.EOF,
		},
		{
			name: "packet continues on a page of another stream",
			pages: [][]byte{
				oggPage(0, []byte{100, 255}, small, large[:255]),
				otherStream(oggPage(continuedPacket, []byte{45, 100}, large[255:300], small)),
			},
			want: [][]byte{small, small},
			err:  io.EOF,
		},
		{
			name:  "stream ends after an unfinished packet",
			pages: [][]byte{oggPage(0, []byte{100, 255}, small, large[:255])},
			want:  [][]byte{small},
			err:   io.EOF,
		},
		{
			name: "stream ends inside a page",
			pages: [][]byte{
				oggPage(0, []byte{100, 255}, small, large[:255]),
				oggPage(continuedPacket, []byte{100}, small)[:50],
			},
			want: [][]byte{small},
			err:  io.ErrUnexpectedEOF,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tags := oggPage(0, []byte{16}, []byte("OpusTags\x00\x00\x00\x00\x00\x00\x00\x00"))
			requirePackets(t, append([][]byte{idPage(), tags}, tt.pages...), tt.want, tt.err)
		})
	}
}

func TestTagsSpanSeveralPages(t *testing.T) {
	tags := append([]byte("OpusTags"), make([]byte, 255*255+92)...)
	small := testPacket(100)

	requirePackets(t, [][]byte{
		idPage(),
		oggPage(0, bytes.Repeat([]byte{255}, 255), tags[:255*255]),
		oggPage(continuedPacket, []byte{100}, tags[255*255:]),
		oggPage(0, []byte{100}, small),
	}, [][]byte{small}, io.EOF)
}

func TestTagsPageMissing(t *testing.T) {
	tags := append([]byte("OpusTags"), make([]byte, 602)...)
	small := testPacket(100)

	for missing := 1; missing <= 3; missing++ {
		pages := [][]byte{
			idPage(),
			oggPage(0, []byte{255}, tags[:255]),
			oggPage(continuedPacket, []byte{255}, tags[255:510]),
			oggPage(continuedPacket, []byte{100}, tags[510:]),
			oggPage(0, []byte{100, 50}, small, small[:50]),
		}
		pages[missing] = nil
		requirePackets(t, pages, [][]byte{small, small[:50]}, io.EOF)
	}
}

// requirePackets numbers the pages, a nil page is a missing one
func requirePackets(t *testing.T, pages, want [][]byte, wantErr error) {
	t.Helper()

	for i, page := range pages {
		if page != nil {
			binary.LittleEndian.PutUint32(page[18:], uint32(i))
		}
	}

	reader, _, err := newWith(bytes.NewReader(bytes.Join(pages, nil)), false)
	require.NoError(t, err)

	for i := range want {
		packet, err := reader.ReadPacket()
		require.NoError(t, err)
		require.Equal(t, want[i], packet, "packet %d", i)
	}

	_, err = reader.ReadPacket()
	require.ErrorIs(t, err, wantErr)
}

func testPacket(size int) []byte {
	packet := make([]byte, size)
	for i := range packet {
		packet[i] = byte(i % 251)
	}
	return packet
}

func idPage() []byte {
	payload := make([]byte, idPagePayloadLength)
	copy(payload, idPageSignature)
	return oggPage(pageHeaderTypeBeginningOfStream, []byte{idPagePayloadLength}, payload)
}

// oggPage builds a page without a checksum
func oggPage(headerType uint8, segmentsTable []byte, payload ...[]byte) []byte {
	page := make([]byte, pageHeaderLen)
	copy(page, pageHeaderSignature)
	page[5] = headerType
	page[26] = uint8(len(segmentsTable))
	page = append(page, segmentsTable...)
	return append(page, bytes.Join(payload, nil)...)
}

func otherStream(page []byte) []byte {
	page[14]++
	return page
}
