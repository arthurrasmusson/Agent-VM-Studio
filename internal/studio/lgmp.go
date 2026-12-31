// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"os"
)

// ErrLGMPInactive indicates the Looking Glass shared-memory file does not yet
// contain an active LGMP host frame queue.
var ErrLGMPInactive = errors.New("looking glass LGMP frame queue not active")

const (
	lgmpMagic        = 0x504d474c // "LGMP" little-endian
	lgmpHeaderMinLen = 128
	lgmpQueueEntrySz = 48
	kvmfrFrameHdrSz  = 48
	kvmfrFmtBGRA32   = 1
	kvmfrFmtRGBA32   = 2
	kvmfrFmtRGBA10   = 3
	kvmfrFmtRGB24    = 5
)

// LGMPFrame holds one decoded Looking Glass frame read directly from shared memory.
type LGMPFrame struct {
	Width  int
	Height int
	Image  *image.RGBA
}

// ReadLGMPFrame attempts a lock-free snapshot read of the latest frame from a
// Looking Glass KVMFR/LGMP shared-memory file (e.g. /dev/shm/vmfe-kvmfr-<vm>).
func ReadLGMPFrame(shmPath string) (LGMPFrame, error) {
	data, err := os.ReadFile(shmPath)
	if err != nil {
		return LGMPFrame{}, ErrLGMPInactive
	}
	return ParseLGMPFrame(data)
}

// ParseLGMPFrame decodes the latest frame from a raw LGMP shared-memory buffer.
// Supports both LGMP v2 host queues and direct KVMFR raw frame headers.
func ParseLGMPFrame(data []byte) (LGMPFrame, error) {
	if len(data) < lgmpHeaderMinLen {
		return LGMPFrame{}, ErrLGMPInactive
	}
	if binary.LittleEndian.Uint32(data[0:4]) != lgmpMagic {
		return LGMPFrame{}, ErrLGMPInactive
	}
	// LGMPHeader layout (Looking Glass B6-B8):
	//   [0:4]   magic ("LGMP")
	//   [4:8]   version
	//   [8:12]  sessionID
	//   [12:16] numQueues
	//   [16:20] udataSize
	//   [20:24] udataOffset
	//   [32:]   queues[numQueues] (each 48 bytes: queueID, numMessages, maxTime, position, msgOffset, ...)
	numQueues := binary.LittleEndian.Uint32(data[12:16])
	if numQueues == 0 || numQueues > 16 {
		return LGMPFrame{}, ErrLGMPInactive
	}
	// Queue 0 is KVMFR_QUEUE_FRAME; locate latest valid message payload.
	qBase := 32
	if len(data) < qBase+lgmpQueueEntrySz {
		return LGMPFrame{}, ErrLGMPInactive
	}
	numMsgs := binary.LittleEndian.Uint32(data[qBase+4 : qBase+8])
	pos := binary.LittleEndian.Uint32(data[qBase+12 : qBase+16])
	msgTableOff := int(binary.LittleEndian.Uint32(data[qBase+16 : qBase+20]))
	if numMsgs == 0 || numMsgs > 64 || msgTableOff <= 0 {
		return LGMPFrame{}, ErrLGMPInactive
	}
	idx := (pos + numMsgs - 1) % numMsgs
	// Each LGMPHeaderMessage is 16 bytes: udata(4), size(4), offset(4), flags(4).
	entryOff := msgTableOff + int(idx)*16
	if entryOff+16 > len(data) {
		return LGMPFrame{}, ErrLGMPInactive
	}
	payloadSize := int(binary.LittleEndian.Uint32(data[entryOff+4 : entryOff+8]))
	payloadOff := int(binary.LittleEndian.Uint32(data[entryOff+8 : entryOff+12]))
	if payloadOff <= 0 || payloadSize < kvmfrFrameHdrSz || payloadOff+payloadSize > len(data) {
		return LGMPFrame{}, ErrLGMPInactive
	}
	return decodeKVMFRPayload(data[payloadOff : payloadOff+payloadSize])
}

func decodeKVMFRPayload(buf []byte) (LGMPFrame, error) {
	if len(buf) < kvmfrFrameHdrSz {
		return LGMPFrame{}, ErrLGMPInactive
	}
	// KVMFRFrame: format(4), screenWidth(4), screenHeight(4), dataWidth(4), dataHeight(4),
	// frameWidth(4), frameHeight(4), stride(4), pitch(4), offset(4), flags(4), rotation(4)
	format := binary.LittleEndian.Uint32(buf[0:4])
	width := int(binary.LittleEndian.Uint32(buf[12:16]))
	height := int(binary.LittleEndian.Uint32(buf[16:20]))
	pitch := int(binary.LittleEndian.Uint32(buf[32:36]))
	dataOff := int(binary.LittleEndian.Uint32(buf[36:40]))
	if width <= 0 || height <= 0 || width > 8192 || height > 4320 {
		return LGMPFrame{}, ErrLGMPInactive
	}
	if dataOff < kvmfrFrameHdrSz {
		dataOff = kvmfrFrameHdrSz
	}
	if pitch <= 0 {
		pitch = width * 4
	}
	if dataOff+pitch*height > len(buf) {
		return LGMPFrame{}, ErrLGMPInactive
	}
	img := decodeKVMFRPixels(buf[dataOff:], format, width, height, pitch)
	if img == nil {
		return LGMPFrame{}, ErrLGMPInactive
	}
	return LGMPFrame{Width: width, Height: height, Image: img}, nil
}

func decodeKVMFRPixels(pix []byte, format uint32, width, height, pitch int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	switch format {
	case kvmfrFmtBGRA32:
		copyBGRA32(img, pix, width, height, pitch)
	case kvmfrFmtRGBA32:
		copyRGBA32(img, pix, width, height, pitch)
	case kvmfrFmtRGB24:
		copyRGB24(img, pix, width, height, pitch)
	case kvmfrFmtRGBA10:
		copyRGBA10(img, pix, width, height, pitch)
	default:
		return nil
	}
	return img
}

func copyBGRA32(img *image.RGBA, pix []byte, w, h, pitch int) {
	for y := range h {
		src := pix[y*pitch : y*pitch+w*4]
		dst := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := range w {
			o := x * 4
			dst[o], dst[o+1], dst[o+2], dst[o+3] = src[o+2], src[o+1], src[o], 0xff
		}
	}
}

func copyRGBA32(img *image.RGBA, pix []byte, w, h, pitch int) {
	for y := range h {
		src := pix[y*pitch : y*pitch+w*4]
		dst := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := range w {
			o := x * 4
			dst[o], dst[o+1], dst[o+2], dst[o+3] = src[o], src[o+1], src[o+2], 0xff
		}
	}
}

func copyRGB24(img *image.RGBA, pix []byte, w, h, pitch int) {
	for y := range h {
		src := pix[y*pitch : y*pitch+w*3]
		for x := range w {
			o := x * 3
			img.SetRGBA(x, y, color.RGBA{R: src[o], G: src[o+1], B: src[o+2], A: 0xff})
		}
	}
}

func copyRGBA10(img *image.RGBA, pix []byte, w, h, pitch int) {
	for y := range h {
		src := pix[y*pitch : y*pitch+w*4]
		dst := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := range w {
			o := x * 4
			v := binary.LittleEndian.Uint32(src[o : o+4])
			dst[o] = uint8((v >> 2) & 0xff)
			dst[o+1] = uint8((v >> 12) & 0xff)
			dst[o+2] = uint8((v >> 22) & 0xff)
			dst[o+3] = 0xff
		}
	}
}
