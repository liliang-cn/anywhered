package termsession

import "bytes"

// SanitizeReplay strips terminal *query* control sequences from buffered output
// before it is replayed to a re-attaching client.
//
// Programs like powerlevel10k probe the terminal during startup with Device
// Attributes (CSI c), Device Status Report (CSI 6n), DECRQM (CSI ? … $p),
// XTVERSION (CSI > q), window-op reports (CSI … t), DECRQSS (DCS $q …) and OSC
// color queries. Those bytes sit in the scrollback ring. When we replay the
// ring to a freshly attached client, its terminal emulator re-parses the
// queries and dutifully *answers* them — and the answers travel back as
// keyboard input, landing as garbage on the shell prompt (e.g.
// "zsh: command not found: 65" / "427t").
//
// Live output is never touched; only the historical replay is cleaned, so
// normal interactive query/response still works.
func SanitizeReplay(b []byte) []byte {
	out := make([]byte, 0, len(b))
	i, n := 0, len(b)
	for i < n {
		c := b[i]
		if c != 0x1b || i+1 >= n {
			out = append(out, c)
			i++
			continue
		}
		switch b[i+1] {
		case '[': // CSI … final(0x40–0x7e)
			j := i + 2
			for j < n && !(b[j] >= 0x40 && b[j] <= 0x7e) {
				j++
			}
			if j >= n { // incomplete tail; keep verbatim
				out = append(out, b[i:]...)
				return out
			}
			seq := b[i : j+1]
			if !csiIsQuery(seq) {
				out = append(out, seq...)
			}
			i = j + 1
		case 'P', ']': // DCS … ST  or  OSC … (BEL|ST)
			j := i + 2
			for j < n {
				if b[j] == 0x07 { // BEL
					j++
					break
				}
				if b[j] == 0x1b && j+1 < n && b[j+1] == '\\' { // ST
					j += 2
					break
				}
				j++
			}
			seq := b[i:min(j, n)]
			drop := (b[i+1] == 'P' && bytes.Contains(seq, []byte("$q"))) || // DECRQSS request
				(b[i+1] == ']' && bytes.Contains(seq, []byte{';', '?'})) // OSC color query
			if !drop {
				out = append(out, seq...)
			}
			i = j
		default:
			out = append(out, c)
			i++
		}
	}
	return out
}

// csiIsQuery reports whether a complete CSI sequence is a capability/status
// *query* (or its echoed report) that a re-attaching emulator would answer.
func csiIsQuery(seq []byte) bool {
	final := seq[len(seq)-1]
	params := seq[2 : len(seq)-1] // between "ESC[" and the final byte
	switch final {
	case 'c': // Device Attributes (query CSI c / CSI >c, or report CSI ?…c)
		return true
	case 'n': // Device Status Report (CSI 5n / 6n / ?6n)
		return true
	case 't': // window manipulation / report
		return true
	case 'q': // XTVERSION is CSI >q; DECSCUSR (CSI Ps SP q) is NOT a query
		return bytes.IndexByte(params, '>') >= 0
	case 'p': // DECRQM is CSI ? Ps $p
		return bytes.IndexByte(params, '$') >= 0
	}
	return false
}
