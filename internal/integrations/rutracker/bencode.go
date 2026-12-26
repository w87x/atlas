package rutracker

import (
	"crypto/sha1"
	"errors"
	"fmt"
	"strconv"
)

// TorrentMeta is everything atlas needs from a .torrent file: the info hash
// identifies the swarm, the name labels the download, and the trackers say
// where to find peers.
type TorrentMeta struct {
	InfoHash [20]byte
	Name     string
	Announce string
	Trackers []string // announce first, then the flattened announce-list
}

// errTruncated is the sentinel for input that ends mid-value.
var errTruncated = errors.New("truncated bencode")

// bparser is a bounds-checked cursor over bencoded bytes. Everything reads
// through the cursor helpers, so malformed input surfaces as an error and
// never as a panic — a hostile or corrupt .torrent file must not take the
// process down.
type bparser struct {
	b []byte
	i int
}

// parseTorrent walks a bencoded .torrent file and extracts the info hash
// (sha1 over the exact raw bytes of the info dictionary), the name, the
// announce URL and the flattened announce-list.
func parseTorrent(b []byte) (TorrentMeta, error) {
	var meta TorrentMeta
	p := &bparser{b: b}
	if err := p.expect('d'); err != nil {
		return TorrentMeta{}, fmt.Errorf("the torrent root is not a dictionary: %w", err)
	}

	var infoStart, infoEnd = -1, -1
	var tiers []string
	for {
		c, err := p.peek()
		if err != nil {
			return TorrentMeta{}, err
		}
		if c == 'e' {
			p.i++
			break
		}
		key, err := p.readString()
		if err != nil {
			return TorrentMeta{}, err
		}
		switch string(key) {
		case "info":
			// The span from the opening d to the closing e is exactly what
			// the info hash is computed over, so it is recorded before the
			// value is skipped.
			start := p.i
			if err := p.skipValue(); err != nil {
				return TorrentMeta{}, err
			}
			infoStart, infoEnd = start, p.i
		case "announce":
			s, err := p.readString()
			if err != nil {
				return TorrentMeta{}, fmt.Errorf("malformed announce: %w", err)
			}
			meta.Announce = string(s)
		case "announce-list":
			tiers, err = p.readAnnounceList()
			if err != nil {
				return TorrentMeta{}, fmt.Errorf("malformed announce-list: %w", err)
			}
		default:
			if err := p.skipValue(); err != nil {
				return TorrentMeta{}, err
			}
		}
	}
	if infoStart < 0 {
		return TorrentMeta{}, errors.New("the .torrent file has no info dictionary")
	}

	meta.InfoHash = sha1.Sum(b[infoStart:infoEnd])

	// The name lives inside info; a second, shallow walk of just that
	// dictionary keeps the root-level walker simple.
	ip := &bparser{b: b, i: infoStart}
	name, err := nameFromInfo(ip)
	if err != nil {
		return TorrentMeta{}, err
	}
	meta.Name = name

	trackers := make([]string, 0, 1+len(tiers))
	if meta.Announce != "" {
		trackers = append(trackers, meta.Announce)
	}
	trackers = append(trackers, tiers...)
	meta.Trackers = trackers
	return meta, nil
}

// nameFromInfo reads the display name out of an info dictionary: the plain
// "name" key, or its "name.utf-8" sibling when the plain name is absent.
func nameFromInfo(p *bparser) (string, error) {
	if err := p.expect('d'); err != nil {
		return "", err
	}
	name := ""
	for {
		c, err := p.peek()
		if err != nil {
			return "", err
		}
		if c == 'e' {
			p.i++
			return name, nil
		}
		key, err := p.readString()
		if err != nil {
			return "", err
		}
		switch string(key) {
		case "name":
			s, err := p.readString()
			if err != nil {
				return "", err
			}
			name = string(s)
		case "name.utf-8":
			s, err := p.readString()
			if err != nil {
				return "", err
			}
			// Sorted keys put "name" before "name.utf-8", so this only fills
			// a gap; if an odd file puts the utf-8 form first, the plain
			// name still wins when it appears later.
			if name == "" {
				name = string(s)
			}
		default:
			if err := p.skipValue(); err != nil {
				return "", err
			}
		}
	}
}

// readAnnounceList reads the list-of-tiers structure and flattens it: the
// magnet carries every tracker as an equal tr= entry, tiering included.
func (p *bparser) readAnnounceList() ([]string, error) {
	if err := p.expect('l'); err != nil {
		return nil, err
	}
	var out []string
	for {
		c, err := p.peek()
		if err != nil {
			return nil, err
		}
		if c == 'e' {
			p.i++
			return out, nil
		}
		if err := p.expect('l'); err != nil {
			return nil, err
		}
		for {
			c, err := p.peek()
			if err != nil {
				return nil, err
			}
			if c == 'e' {
				p.i++
				break
			}
			s, err := p.readString()
			if err != nil {
				return nil, err
			}
			out = append(out, string(s))
		}
	}
}

// skipValue advances past one value of any type.
func (p *bparser) skipValue() error {
	c, err := p.peek()
	if err != nil {
		return err
	}
	switch {
	case c == 'd' || c == 'l':
		p.i++
		for {
			c2, err := p.peek()
			if err != nil {
				return err
			}
			if c2 == 'e' {
				p.i++
				return nil
			}
			if c == 'd' {
				// A dictionary is key/value pairs; the key must be skipped
				// too, or the next value would be misread as a key.
				if _, err := p.readString(); err != nil {
					return err
				}
			}
			if err := p.skipValue(); err != nil {
				return err
			}
		}
	case c == 'i':
		return p.skipInt()
	default:
		_, err := p.readString()
		return err
	}
}

// skipInt advances past i<number>e, validating the digits.
func (p *bparser) skipInt() error {
	if err := p.expect('i'); err != nil {
		return err
	}
	digits := 0
	for {
		c, err := p.peek()
		if err != nil {
			return err
		}
		p.i++
		if c == 'e' {
			if digits == 0 {
				return fmt.Errorf("bencode integer without digits")
			}
			return nil
		}
		if c == '-' && digits == 0 {
			continue
		}
		if c < '0' || c > '9' {
			return fmt.Errorf("bad character %q in bencode integer", c)
		}
		digits++
	}
}

// expect consumes one exact byte.
func (p *bparser) expect(want byte) error {
	c, err := p.peek()
	if err != nil {
		return err
	}
	if c != want {
		return fmt.Errorf("expected %q, found %q", want, c)
	}
	p.i++
	return nil
}

// peek returns the current byte without consuming it.
func (p *bparser) peek() (byte, error) {
	if p.i >= len(p.b) {
		return 0, errTruncated
	}
	return p.b[p.i], nil
}

// readString reads a <length>:<bytes> string.
func (p *bparser) readString() ([]byte, error) {
	start := p.i
	digits := 0
	for {
		if p.i >= len(p.b) {
			return nil, errTruncated
		}
		c := p.b[p.i]
		if c == ':' {
			if digits == 0 {
				return nil, fmt.Errorf("bencode string without a length")
			}
			p.i++
			n, err := strconv.Atoi(string(p.b[start : start+digits]))
			if err != nil {
				return nil, fmt.Errorf("bad bencode string length: %w", err)
			}
			if n < 0 || p.i+n > len(p.b) {
				return nil, errTruncated
			}
			s := p.b[p.i : p.i+n]
			p.i += n
			return s, nil
		}
		if c < '0' || c > '9' {
			return nil, fmt.Errorf("bad character %q in bencode string length", c)
		}
		digits++
		p.i++
	}
}
