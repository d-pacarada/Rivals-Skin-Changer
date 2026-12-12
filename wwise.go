package main

// Wwise sound banks (.bnk): reading and writing them, for repacking sound mods whose
// banks hold every sound whole (soundmod.go).

import (
	"bytes"
	"encoding/binary"
	"errors"
)

type wwSection struct {
	tag  string
	data []byte
}

type wwObj struct {
	typ  byte
	id   uint32
	data []byte // starts with the 4-byte ID
}

type wwMedia struct {
	id   uint32
	data []byte
}

type wwBank struct {
	secs  []wwSection
	objs  []wwObj
	media []wwMedia
}

const (
	wwEvent      = 4
	wwActorMixer = 7
)

func parseBank(b []byte) (*wwBank, error) {
	le := binary.LittleEndian
	bk := &wwBank{}
	var didx, data []byte
	for p := 0; p < len(b); {
		if p+8 > len(b) {
			return nil, errors.New("sound bank is cut short")
		}
		tag := string(b[p : p+4])
		n := int(le.Uint32(b[p+4:]))
		if p+8+n > len(b) {
			return nil, errors.New("sound bank is cut short")
		}
		d := b[p+8 : p+8+n]
		bk.secs = append(bk.secs, wwSection{tag, d})
		switch tag {
		case "DIDX":
			didx = d
		case "DATA":
			data = d
		case "HIRC":
			if len(d) < 4 {
				return nil, errors.New("sound bank HIRC is damaged")
			}
			cnt := int(le.Uint32(d))
			q := 4
			for i := 0; i < cnt; i++ {
				if q+9 > len(d) {
					return nil, errors.New("sound bank HIRC is damaged")
				}
				sz := int(le.Uint32(d[q+1:]))
				if sz < 4 || q+5+sz > len(d) {
					return nil, errors.New("sound bank HIRC is damaged")
				}
				bk.objs = append(bk.objs, wwObj{d[q], le.Uint32(d[q+5:]), d[q+5 : q+5+sz]})
				q += 5 + sz
			}
		}
		p += 8 + n
	}
	if len(bk.secs) == 0 || bk.secs[0].tag != "BKHD" {
		return nil, errors.New("not a Wwise sound bank")
	}
	for i := 0; i+12 <= len(didx); i += 12 {
		id, off, sz := le.Uint32(didx[i:]), int(le.Uint32(didx[i+4:])), int(le.Uint32(didx[i+8:]))
		if off+sz > len(data) {
			return nil, errors.New("sound bank media index is damaged")
		}
		bk.media = append(bk.media, wwMedia{id, data[off : off+sz]})
	}
	return bk, nil
}

func (bk *wwBank) section(tag string) []byte {
	for _, s := range bk.secs {
		if s.tag == tag {
			return s.data
		}
	}
	return nil
}

func (bk *wwBank) bankID() uint32 {
	h := bk.section("BKHD")
	if len(h) < 8 {
		return 0
	}
	return binary.LittleEndian.Uint32(h[4:])
}

// encode writes the bank back out, rebuilding DIDX, DATA and HIRC from media and objs.
func (bk *wwBank) encode() []byte {
	le := binary.LittleEndian
	var didx, data, hirc bytes.Buffer
	for _, m := range bk.media {
		for data.Len()%16 != 0 {
			data.WriteByte(0)
		}
		_ = binary.Write(&didx, le, m.id)
		_ = binary.Write(&didx, le, uint32(data.Len()))
		_ = binary.Write(&didx, le, uint32(len(m.data)))
		data.Write(m.data)
	}
	_ = binary.Write(&hirc, le, uint32(len(bk.objs)))
	for _, o := range bk.objs {
		hirc.WriteByte(o.typ)
		_ = binary.Write(&hirc, le, uint32(len(o.data)))
		hirc.Write(o.data)
	}
	var out bytes.Buffer
	sec := func(tag string, d []byte) {
		out.WriteString(tag)
		_ = binary.Write(&out, le, uint32(len(d)))
		out.Write(d)
	}
	hasData := bk.section("DIDX") != nil
	for _, s := range bk.secs {
		switch s.tag {
		case "BKHD":
			h := s.data
			core := len(h)
			for core > 40 && h[core-1] == 0 {
				core--
			}
			core = (core + 3) &^ 3
			hd := append([]byte{}, h[:core]...)
			if hasData || didx.Len() > 0 {
				// the media in DATA must start on a 16-byte boundary in the file
				for (8+len(hd)+8+didx.Len()+8)%16 != 0 {
					hd = append(hd, 0, 0, 0, 0)
				}
			}
			sec("BKHD", hd)
			if !hasData && didx.Len() > 0 {
				sec("DIDX", didx.Bytes())
				sec("DATA", data.Bytes())
			}
		case "DIDX":
			sec("DIDX", didx.Bytes())
		case "DATA":
			sec("DATA", data.Bytes())
		case "HIRC":
			sec("HIRC", hirc.Bytes())
		default:
			sec(s.tag, s.data)
		}
	}
	return out.Bytes()
}
