package proto

import (
	"encoding/binary"
	"fmt"
	"io"
)

// 数据流握手:OPEN → OK / ERR,之后是纯字节双向转发。
const (
	dataOpenByte byte = 0x01
	dataOKByte   byte = 0x00
	dataErrByte  byte = 0x02
)

// Error 是协议层错误(带错误码)。错误码集中定义,见 errcode.go。
type Error struct {
	Code uint16
	Msg  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("E%d: %s", e.Code, e.Msg)
}

// NewErr 构造携带标准文案的协议错误。
func NewErr(code uint16) *Error {
	return &Error{Code: code, Msg: ErrText(code)}
}

// WriteDataOpen 写数据流首帧:[0x01][u16 idlen][channel_id]。
func WriteDataOpen(w io.Writer, channelID string) error {
	if len(channelID) == 0 || len(channelID) > MaxChannelIDLen {
		return fmt.Errorf("proto: bad channel id %q", channelID)
	}
	buf := make([]byte, 3+len(channelID))
	buf[0] = dataOpenByte
	binary.BigEndian.PutUint16(buf[1:3], uint16(len(channelID)))
	copy(buf[3:], channelID)
	_, err := w.Write(buf)
	return err
}

// ReadDataOpen 读数据流首帧,返回 channel_id。
func ReadDataOpen(r io.Reader) (string, error) {
	var hdr [3]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return "", err
	}
	if hdr[0] != dataOpenByte {
		return "", fmt.Errorf("proto: bad data open header %#x", hdr[0])
	}
	n := binary.BigEndian.Uint16(hdr[1:3])
	if n == 0 || n > MaxChannelIDLen {
		return "", fmt.Errorf("proto: bad channel id length %d", n)
	}
	id := make([]byte, n)
	if _, err := io.ReadFull(r, id); err != nil {
		return "", err
	}
	return string(id), nil
}

// WriteDataOK 写应答 0x00。
func WriteDataOK(w io.Writer) error {
	_, err := w.Write([]byte{dataOKByte})
	return err
}

// WriteDataErr 写应答 [0x02][u16 code][u16 msglen][msg]。
func WriteDataErr(w io.Writer, code uint16, msg string) error {
	if len(msg) > 0xFFFF {
		msg = msg[:0xFFFF]
	}
	buf := make([]byte, 5+len(msg))
	buf[0] = dataErrByte
	binary.BigEndian.PutUint16(buf[1:3], code)
	binary.BigEndian.PutUint16(buf[3:5], uint16(len(msg)))
	copy(buf[5:], msg)
	_, err := w.Write(buf)
	return err
}

// ReadDataResult 读应答。nil 表示 OK;非 nil 为 *Error。
func ReadDataResult(r io.Reader) error {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return err
	}
	switch b[0] {
	case dataOKByte:
		return nil
	case dataErrByte:
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return err
		}
		code := binary.BigEndian.Uint16(hdr[0:2])
		n := binary.BigEndian.Uint16(hdr[2:4])
		msg := make([]byte, n)
		if _, err := io.ReadFull(r, msg); err != nil {
			return err
		}
		return &Error{Code: code, Msg: string(msg)}
	default:
		return fmt.Errorf("proto: bad data result byte %#x", b[0])
	}
}

// MaxDatagramPayload 是单个 UDP 报文经数据报帧封装后的载荷上限。
// QUIC DATAGRAM 有 ~1350 字节预算,超出即丢弃(语义:不重传,丢包由
// 业务层处理);TCP lane 上同样沿用该上限,保持两载体一致。
const MaxDatagramPayload = 1300

// EncodeDatagram 编码数据报帧 [u32 sid][u16 plen][payload],可传入 dst
// 复用缓冲。payload 超上限返回 nil。
func EncodeDatagram(dst []byte, sid uint32, payload []byte) []byte {
	if len(payload) > MaxDatagramPayload {
		return nil
	}
	buf := make([]byte, 0, 6+len(payload))
	buf = append(buf, byte(sid>>24), byte(sid>>16), byte(sid>>8), byte(sid))
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], uint16(len(payload)))
	buf = append(buf, p[:]...)
	buf = append(buf, payload...)
	_ = dst
	return buf
}

// DecodeDatagram 解码数据报帧。
func DecodeDatagram(b []byte) (sid uint32, payload []byte, err error) {
	if len(b) < 6 {
		return 0, nil, fmt.Errorf("proto: datagram frame too short (%d)", len(b))
	}
	sid = binary.BigEndian.Uint32(b[0:4])
	n := binary.BigEndian.Uint16(b[4:6])
	if int(n) != len(b)-6 {
		return 0, nil, fmt.Errorf("proto: datagram length mismatch: hdr %d, got %d", n, len(b)-6)
	}
	return sid, b[6:], nil
}
