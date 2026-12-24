package x11

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"io"
	"unicode/utf8"
)

// Copy is from the X display to the browser, Paste is the reverse.
type Clipboard struct {
	Copy, Paste bool
	PasteLimit  int
}

const (
	maxCutText = 256 << 10 // Xvnc's default, in bytes

	// Extended Clipboard actions occupy the high byte of the flags.
	clipCaps    = 1 << 24
	clipRequest = 1 << 25
	clipNotify  = 1 << 27
	clipProvide = 1 << 28
	clipUTF8    = 1
)

func (c *webClient) clipboardMessage(data []byte) []byte {
	partial := c.cutText != nil
	if partial {
		data = append(c.cutText, data...)
	}
	c.cutText = nil
	if len(data) < 8 {
		c.cutText = bytes.Clone(data)
		return nil
	}
	// RFB uses a negative length for Extended Clipboard.
	size := int64(int32(binary.BigEndian.Uint32(data[4:])))
	if size < 0 {
		size = -size
	}
	if size > maxCutText || int64(len(data)) > 8+size {
		// A malformed length loses framing. Close only the graphical channel.
		_ = c.Close()
		return nil
	}
	if int64(len(data)) < 8+size {
		if !partial || cap(data) < int(8+size) {
			data = append(make([]byte, 0, 8+size), data...)
		}
		c.cutText = data
		return nil
	}
	return data
}

func (c *webClient) cancelPaste() {
	if !c.pastePending {
		return
	}
	c.pastePending = false
	// An empty Notify releases Xvnc's pending selection request. Otherwise
	// the next Provide can satisfy both the old and the new paste.
	c.writeMessage([]byte{6, 0, 0, 0, 0xff, 0xff, 0xff, 0xfc, clipNotify >> 24, 0, 0, 0})
}

func (c *webClient) sendClipboard(data []byte, p Clipboard) {
	var flags uint32
	if data[4]&0x80 == 0 {
		// Standard ClientCutText uses one byte per Latin-1 character.
		if p.PasteLimit > 0 && len(data)-8 > p.PasteLimit {
			return
		}
	} else {
		if len(data) < 12 {
			return
		}
		flags = binary.BigEndian.Uint32(data[8:])
		// Negotiation and copy requests are independent of an ongoing paste.
		if flags&clipCaps != 0 || (flags == clipRequest|clipUTF8 && p.Copy) {
			c.writeMessage(data)
			return
		}
		switch flags {
		case clipNotify, clipNotify | clipUTF8:
		case clipProvide | clipUTF8:
			if !c.pastePending || !p.Paste || !p.validText(data[12:]) {
				c.cancelPaste()
				return
			}
		default:
			return
		}
	}
	if !p.Paste || c.discardCutText || (c.input != nil && c.input(true) != nil) {
		c.cancelPaste()
		return
	}
	c.pastePending = flags == clipNotify|clipUTF8
	c.writeMessage(data)
}

// noVNC encodes text as a length-prefixed, NUL-terminated UTF-8 string
// with CRLF line endings. Count characters as Luna does, not compressed bytes.
func (p Clipboard) validText(data []byte) bool {
	if p.PasteLimit <= 0 {
		return true
	}
	r, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return false
	}
	defer r.Close()
	var size uint32
	if binary.Read(r, binary.BigEndian, &size) != nil || size == 0 || size > maxCutText {
		return false
	}
	text := make([]byte, size)
	if _, err := io.ReadFull(r, text); err != nil || text[size-1] != 0 || !utf8.Valid(text) {
		return false
	}
	return utf8.RuneCount(text)-1-bytes.Count(text, []byte("\r\n")) <= p.PasteLimit
}
