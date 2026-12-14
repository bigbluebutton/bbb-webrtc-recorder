package oracle_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus/oracle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAV1DecoderArgs(t *testing.T) {
	want := []string{"-c:v", "libdav1d", "-flags", "low_delay"}
	args := oracle.AV1Decoder.Args()
	assert.Equal(t, want, args)

	_ = append(args[:2], "-x", "-y")
	assert.Equal(t, want, oracle.AV1Decoder.Args(), "a caller cannot change the decoder")
}

func TestDecoderCheck(t *testing.T) {
	const list = `Decoders:
 V..... = Video
 ------
 V....D libdav1d             dav1d AV1 decoder by VideoLAN (codec av1)
 V....D libaom-av1           libaom AV1 (codec av1)
`
	for _, tt := range []struct {
		name, script, decoder, err string
	}{
		{"listed", "cat <<'END'\n" + list + "END\n", "libdav1d", ""},
		{"not listed", "cat <<'END'\n" + list + "END\n", "av1_qsv", "ffmpeg has no av1_qsv decoder"},
		{"only in a description", "cat <<'END'\n" + list + "END\n", "dav1d", "ffmpeg has no dav1d decoder"},
		{"ffmpeg fails", "exit 1\n", "libdav1d", "ffmpeg -decoders: exit status 1"},
		{"no ffmpeg", "", "libdav1d", "executable file not found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.script != "" {
				script := "#!/bin/sh\nPATH=/usr/bin:/bin\n" + tt.script
				require.NoError(t, os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o700))
			}
			t.Setenv("PATH", dir)

			err := oracle.Decoder{Name: tt.decoder}.Check()
			if tt.err == "" {
				require.NoError(t, err)

				return
			}
			assert.ErrorContains(t, err, tt.err)
		})
	}
}
