package main

import (
	"fmt"
	"strings"
)

// renderTranscript formats segments as txt, md or srt.
func renderTranscript(segs []segment, format, title string) (string, error) {
	var b strings.Builder
	switch format {
	case "txt":
		for _, s := range segs {
			fmt.Fprintf(&b, "[%s] %s: %s\n", clock(s.ms("start_time")), speaker(s), strings.TrimSpace(s.str("content")))
		}
	case "md":
		fmt.Fprintf(&b, "# %s\n", title)
		last := ""
		for _, s := range segs {
			if sp := speaker(s); sp != last {
				fmt.Fprintf(&b, "\n**%s** (%s)\n\n", sp, clock(s.ms("start_time")))
				last = sp
			}
			fmt.Fprintf(&b, "%s\n", strings.TrimSpace(s.str("content")))
		}
	case "srt":
		for i, s := range segs {
			fmt.Fprintf(&b, "%d\n%s --> %s\n%s: %s\n\n", i+1, srtTime(s.ms("start_time")), srtTime(s.ms("end_time")),
				speaker(s), strings.TrimSpace(s.str("content")))
		}
	default:
		return "", fmt.Errorf("unknown format %q: use txt, md, srt or json", format)
	}
	return b.String(), nil
}

func speaker(s segment) string { return or(or(s.str("speaker"), s.str("original_speaker")), "Speaker") }

func srtTime(ms int64) string { return fmt.Sprintf("%s,%03d", clock(ms), ms%1000) }
