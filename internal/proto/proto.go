// Package proto 定义 ZZ 三端共用的线上协议:流角色、控制流帧、数据流
// 握手、UDP 数据报帧与错误码。协议只在这一处定义。
//
// 每条流的首字节是角色字节,由发起方写入,接受方 peek:
//
//	'C' 控制流:[u32 len][JSON Envelope] 帧
//	'O' 数据流:OPEN 握手后跟纯字节
//	'L' 数据报 lane(仅 TCP fallback 载体):[u32 len][数据报帧]
//
// UDP 业务报文一律走数据报帧 [u32 sid][u16 len][payload],QUIC 上用
// 原生 DATAGRAM 承载,TCP fallback 上走 lane 流。流(stream)可靠有序,
// 会破坏 UDP「不重传」的语义,绝不承载 UDP 报文。
package proto

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

// Role 是每条流的首字节。
type Role byte

const (
	RoleControl Role = 'C'
	RoleData    Role = 'O'
	RoleLane    Role = 'L'
)

func (r Role) String() string {
	switch r {
	case RoleControl:
		return "control"
	case RoleData:
		return "data"
	case RoleLane:
		return "lane"
	default:
		return fmt.Sprintf("role(%d)", byte(r))
	}
}

// MaxControlFrameSize 限制单个控制帧(JSON 载荷)大小。
const MaxControlFrameSize = 4 << 20

// MaxChannelIDLen 限制 channel_id 长度。
const MaxChannelIDLen = 4096

// Envelope 是控制流上的 JSON 消息信封。
type Envelope struct {
	Type string          `json:"type"`
	Seq  uint64          `json:"seq,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// WriteControlFrame 写入一帧 [u32 len][JSON]。
func WriteControlFrame(w io.Writer, env *Envelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("proto: marshal control frame: %w", err)
	}
	if len(b) > MaxControlFrameSize {
		return fmt.Errorf("proto: control frame too large (%d bytes)", len(b))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// ReadControlFrame 读取一帧并解析信封。Data 保持原始 JSON,由调用方按
// 消息类型严格解码。
func ReadControlFrame(r io.Reader) (*Envelope, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > MaxControlFrameSize {
		return nil, fmt.Errorf("proto: control frame too large (%d bytes)", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	var env Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("proto: bad control frame: %w", err)
	}
	return &env, nil
}

// Decode 把 env.Data 严格解码到 v(未知字段即错误)。三端同仓同版,
// 控制消息一律严格解码。
func (env *Envelope) Decode(v any) error {
	if len(env.Data) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(env.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("proto: bad %s payload: %w", env.Type, err)
	}
	return nil
}

// Reply 构造一个同 Seq 的应答信封。
func (env *Envelope) Reply(typ string, data any) *Envelope {
	out := &Envelope{Type: typ, Seq: env.Seq}
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return out
		}
		out.Data = b
	}
	return out
}

// NewEnvelope 构造信封。
func NewEnvelope(typ string, data any) *Envelope {
	env := &Envelope{Type: typ}
	if data != nil {
		if b, err := json.Marshal(data); err == nil {
			env.Data = b
		}
	}
	return env
}
