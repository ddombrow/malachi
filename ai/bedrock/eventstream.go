package bedrock

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// AWS event streams frame each message in binary:
//
//	total length (4) | headers length (4) | prelude CRC (4)
//	headers | payload | message CRC (4)
//
// Both CRCs are CRC-32 (IEEE): the prelude's over the first 8 bytes, the
// message's over everything before it. A header is a 1-byte name length,
// the name, a 1-byte value type and the value.
// https://docs.aws.amazon.com/AmazonS3/latest/API/RESTSelectObjectAppendix.html

// frame is one decoded message.
type frame struct {
	headers map[string]string // string-valued headers; others are skipped
	payload []byte
}

// maxFrame bounds a message, so a corrupt length cannot ask for gigabytes.
const maxFrame = 16 << 20

type frameReader struct{ r *bufio.Reader }

func newFrameReader(r io.Reader) *frameReader { return &frameReader{r: bufio.NewReader(r)} }

// next reads one frame; io.EOF means the stream ended between frames.
func (fr *frameReader) next() (frame, error) {
	var prelude [12]byte
	if _, err := io.ReadFull(fr.r, prelude[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return frame{}, errors.New("event stream: truncated prelude")
		}
		return frame{}, err
	}
	total := binary.BigEndian.Uint32(prelude[0:4])
	hlen := binary.BigEndian.Uint32(prelude[4:8])
	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:12]) {
		return frame{}, errors.New("event stream: prelude checksum mismatch")
	}
	if total < 16 || total > maxFrame || hlen > total-16 {
		return frame{}, fmt.Errorf("event stream: bad lengths (total %d, headers %d)", total, hlen)
	}
	rest := make([]byte, total-12)
	if _, err := io.ReadFull(fr.r, rest); err != nil {
		if err != io.EOF && !errors.Is(err, io.ErrUnexpectedEOF) {
			return frame{}, err // the connection's, such as a timeout
		}
		return frame{}, errors.New("event stream: truncated message")
	}
	body, sum := rest[:len(rest)-4], binary.BigEndian.Uint32(rest[len(rest)-4:])
	h := crc32.NewIEEE()
	h.Write(prelude[:])
	h.Write(body)
	if h.Sum32() != sum {
		return frame{}, errors.New("event stream: message checksum mismatch")
	}
	headers, err := parseHeaders(body[:hlen])
	if err != nil {
		return frame{}, err
	}
	return frame{headers: headers, payload: body[hlen:]}, nil
}

// Header value types, and the sizes of the fixed-length ones.
var fixedSize = map[byte]int{0: 0, 1: 0, 2: 1, 3: 2, 4: 4, 5: 8, 8: 8, 9: 16}

const (
	typeBytes  = 6
	typeString = 7
)

func parseHeaders(b []byte) (map[string]string, error) {
	out := map[string]string{}
	for len(b) > 0 {
		n := int(b[0])
		if len(b) < 1+n+1 {
			return nil, errors.New("event stream: truncated header")
		}
		name, typ := string(b[1:1+n]), b[1+n]
		b = b[2+n:]
		switch typ {
		case typeBytes, typeString:
			if len(b) < 2 {
				return nil, errors.New("event stream: truncated header value")
			}
			l := int(binary.BigEndian.Uint16(b))
			if len(b) < 2+l {
				return nil, errors.New("event stream: truncated header value")
			}
			if typ == typeString {
				out[name] = string(b[2 : 2+l])
			}
			b = b[2+l:]
		default:
			size, ok := fixedSize[typ]
			if !ok || len(b) < size {
				return nil, fmt.Errorf("event stream: header %q has bad type %d", name, typ)
			}
			b = b[size:]
		}
	}
	return out, nil
}
