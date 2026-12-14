package oracle

import (
	"fmt"
	"os/exec"
	"strings"
)

// Decoder is an ffmpeg decoder and the options it needs.
type Decoder struct {
	Name    string
	Options []string
}

// AV1Decoder names, in one place, the decoder and options that every AV1
// decode check uses.
var AV1Decoder = Decoder{Name: "libdav1d", Options: []string{"-flags", "low_delay"}}

// Args returns the ffmpeg options that pick d. They go before -i.
func (d Decoder) Args() []string {
	return append([]string{"-c:v", d.Name}, d.Options...)
}

// Check returns an error unless the ffmpeg on PATH has d.
func (d Decoder) Check() error {
	out, err := exec.Command("ffmpeg", "-hide_banner", "-decoders").Output()
	if err != nil {
		return fmt.Errorf("ffmpeg -decoders: %w", err)
	}
	// A line is the decoder's flags, its name and a description.
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) > 1 && f[1] == d.Name {
			return nil
		}
	}

	return fmt.Errorf("ffmpeg has no %s decoder", d.Name)
}
