package appstats

import (
	"math"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/pubsub/events"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/types"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useFreshRegistry points the default registry at an empty one for the
// test, so RegisterMetrics can run once per test run.
func useFreshRegistry(t *testing.T) *prometheus.Registry {
	t.Helper()

	registry := prometheus.NewRegistry()
	registerer, gatherer := prometheus.DefaultRegisterer, prometheus.DefaultGatherer
	prometheus.DefaultRegisterer, prometheus.DefaultGatherer = registry, registry

	t.Cleanup(func() {
		prometheus.DefaultRegisterer, prometheus.DefaultGatherer = registerer, gatherer
	})

	return registry
}

func TestRegisterMetricsExportsKnownConstraintSeries(t *testing.T) {
	registry := useFreshRegistry(t)
	RegisterMetrics()

	families, err := registry.Gather()
	assert.NoError(t, err)

	series := map[string]int{
		"recorder_constrained_captures_total":       0,
		"recorder_constrained_captures_active":      0,
		"recorder_capture_constraint_changes_total": 0,
		"recorder_disk_pressure_transitions_total":  0,
	}

	for _, family := range families {
		if _, ok := series[family.GetName()]; !ok {
			continue
		}

		for _, metric := range family.GetMetric() {
			value := metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
			assert.InDelta(t, 0, value, 0, family.GetName())
			series[family.GetName()]++
		}
	}

	assert.Equal(t, 1, series["recorder_constrained_captures_total"])
	assert.Equal(t, 1, series["recorder_constrained_captures_active"])
	assert.Equal(t, 2, series["recorder_capture_constraint_changes_total"])
	assert.Equal(t, 2, series["recorder_disk_pressure_transitions_total"])
}

func TestDiskByteGaugesReadNaNUntilFirstCheck(t *testing.T) {
	registry := useFreshRegistry(t)
	RegisterMetrics()

	families, err := registry.Gather()
	assert.NoError(t, err)

	seen := 0

	for _, family := range families {
		switch family.GetName() {
		case "recorder_disk_free_bytes", "recorder_disk_total_bytes":
			seen++

			assert.True(t, math.IsNaN(family.GetMetric()[0].GetGauge().GetValue()), family.GetName())
		}
	}

	assert.Equal(t, 2, seen)
}

func TestUpdateCaptureMetricsMediaClock(t *testing.T) {
	registry := useFreshRegistry(t)
	RegisterMetrics()

	// The series are package globals, so a repeated run starts from the
	// values of the run before. The test checks what its updates add.
	read := func() map[string]float64 {
		families, err := registry.Gather()
		require.NoError(t, err)

		got := map[string]float64{}
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				labels := map[string]string{}
				for _, l := range metric.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				if labels["mime"] != "audio/red" {
					continue
				}
				switch family.GetName() {
				case "recorder_media_clock_inserted_gaps_total", "recorder_media_clock_inserted_gap_seconds_total":
					got[family.GetName()] = metric.GetCounter().GetValue()
				case "recorder_media_clock_rate_ratio", "recorder_media_clock_end_lag_seconds":
					got[family.GetName()+"_count"] = float64(metric.GetHistogram().GetSampleCount())
					got[family.GetName()+"_sum"] = metric.GetHistogram().GetSampleSum()
				}
			}
		}

		return got
	}
	before := read()

	// A RED microphone, as the LiveKit adapter reports it.
	track := func(arrivalMs int64) *TrackStats {
		return &TrackStats{Source: "MICROPHONE", TrackKind: "audio", MimeType: "audio/opus", PubMimeType: "audio/red",
			MediaClock: &types.MediaClockStats{ArrivalDurationMs: arrivalMs, RateRatio: 0.978, InsertedGaps: 54, InsertedGapMs: 1340, LagMs: 30}}
	}
	UpdateCaptureMetrics(&CaptureStats{Tracks: map[string]*TrackStats{"MICROPHONE": track(60000)}})
	// Too short for the rate and the lag; its corrections still count.
	UpdateCaptureMetrics(&CaptureStats{Tracks: map[string]*TrackStats{"MICROPHONE": track(5000)}})

	after := read()
	for name, want := range map[string]float64{
		"recorder_media_clock_inserted_gaps_total":        108,
		"recorder_media_clock_inserted_gap_seconds_total": 2.68,
		"recorder_media_clock_rate_ratio_count":           1,
		"recorder_media_clock_rate_ratio_sum":             0.978,
		"recorder_media_clock_end_lag_seconds_count":      1,
		"recorder_media_clock_end_lag_seconds_sum":        0.03,
	} {
		assert.InDelta(t, want, after[name]-before[name], 1e-9, name)
	}
}

// captureSeries returns the capture series of source in registry, keyed by
// family name and, where the family has them, its kind and reason labels. A
// value is a counter's value or a histogram's sample count.
func captureSeries(t *testing.T, registry *prometheus.Registry, source string) map[string]float64 {
	t.Helper()

	families, err := registry.Gather()
	require.NoError(t, err)

	got := map[string]float64{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range metric.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["source"] != source {
				continue
			}
			key := family.GetName()
			for _, name := range []string{"kind", "reason"} {
				if value, ok := labels[name]; ok {
					key += "{" + name + "=" + value + "}"
				}
			}
			got[key] = metric.GetCounter().GetValue() + float64(metric.GetHistogram().GetSampleCount())
		}
	}

	return got
}

func TestUpdateCaptureMetricsAddsVP8PictureIDsForVP8Only(t *testing.T) {
	registry := useFreshRegistry(t)
	RegisterMetrics()

	const name = "recorder_vp8_picture_id_discontinuities_total"
	track := func(source, kind, mime, pubMime string) *TrackStats {
		return &TrackStats{Source: source, TrackKind: kind, MimeType: mime, PubMimeType: pubMime,
			Buffer: &BufferStatsWrapper{}, RecorderTrackStats: &types.RecorderTrackStats{
				VP8PicIDDiscontInfo: types.DiscontinuityInfo{Count: 2},
			}}
	}
	vp8 := track("vp8-picture-ids-vp8", "video", "video/VP8", "video/VP8")
	// A camera LiveKit sends in its VP8 backup codec.
	backup := track("vp8-picture-ids-backup", "video", "video/VP8", "video/H264")
	h264 := track("vp8-picture-ids-h264", "video", "video/H264", "video/H264")
	mic := track("vp8-picture-ids-mic", "audio", "audio/opus", "audio/red")
	before := captureSeries(t, registry, vp8.Source)[name]
	beforeBackup := captureSeries(t, registry, backup.Source)[name]

	UpdateCaptureMetrics(&CaptureStats{Tracks: map[string]*TrackStats{"a": vp8, "b": backup, "c": h264, "d": mic}})

	assert.InDelta(t, before+2, captureSeries(t, registry, vp8.Source)[name], 0)
	assert.InDelta(t, beforeBackup+2, captureSeries(t, registry, backup.Source)[name], 0)
	assert.NotContains(t, captureSeries(t, registry, h264.Source), name)
	assert.NotContains(t, captureSeries(t, registry, mic.Source), name)
}

func TestUpdateCaptureMetricsWritesEachSeriesForItsTrackKind(t *testing.T) {
	registry := useFreshRegistry(t)
	RegisterMetrics()

	track := func(source, kind, mime string) *TrackStats {
		return &TrackStats{Source: source, TrackKind: kind, MimeType: mime, PubMimeType: mime,
			Adapter: &AdapterTrackStats{}, Buffer: &BufferStatsWrapper{PacketsPushed: 100},
			RecorderTrackStats: &types.RecorderTrackStats{BaseTrackStats: types.BaseTrackStats{
				AvgSampleDurationMs: 20, WrittenSamples: 50, RTPDiscontInfo: types.DiscontinuityInfo{Count: 3},
			}}}
	}
	camera := track("kinds-camera", "video", "video/VP8")
	mic := track("kinds-mic", "audio", "audio/opus")
	beforeCamera := captureSeries(t, registry, camera.Source)
	beforeMic := captureSeries(t, registry, mic.Source)

	UpdateCaptureMetrics(&CaptureStats{Tracks: map[string]*TrackStats{"CAMERA": camera, "MICROPHONE": mic}})

	added := func(before, after map[string]float64) map[string]float64 {
		for key, value := range after {
			after[key] = value - before[key]
		}
		return after
	}
	assert.Equal(t, map[string]float64{
		"recorder_pli_requests_total":                        0,
		"recorder_packet_loss_buffer_percentage{kind=video}": 1,
		"recorder_sample_duration_ms{kind=video}":            1,
		"recorder_frame_size_bytes{kind=video}":              1,
		"recorder_rtp_discontinuities_total{kind=video}":     3,
		"recorder_vp8_picture_id_discontinuities_total":      0,
		"recorder_keyframes_total":                           0,
		"recorder_written_samples_total{kind=video}":         50,
		"recorder_discarded_frames_total{reason=routine}":    0,
		"recorder_discarded_frames_total{reason=malformed}":  0,
		"recorder_discarded_frames_total{reason=invalid}":    0,
		"recorder_discarded_frames_total{reason=too_large}":  0,
	}, added(beforeCamera, captureSeries(t, registry, camera.Source)))
	assert.Equal(t, map[string]float64{
		"recorder_packet_loss_buffer_percentage{kind=audio}": 1,
		"recorder_sample_duration_ms{kind=audio}":            1,
		"recorder_rtp_discontinuities_total{kind=audio}":     3,
		"recorder_written_samples_total{kind=audio}":         50,
	}, added(beforeMic, captureSeries(t, registry, mic.Source)))
}

func TestUpdateCaptureMetricsCountsDiscardedFramesByReason(t *testing.T) {
	registry := useFreshRegistry(t)
	RegisterMetrics()

	const name = "recorder_discarded_frames_total"
	camera := &TrackStats{Source: "discards-camera", TrackKind: "video", MimeType: "video/H264", PubMimeType: "video/H264",
		Buffer: &BufferStatsWrapper{}, RecorderTrackStats: &types.RecorderTrackStats{
			DiscardedFrames: map[string]int{"routine": 3, "malformed": 1},
		}}
	before := captureSeries(t, registry, camera.Source)

	UpdateCaptureMetrics(&CaptureStats{Tracks: map[string]*TrackStats{"CAMERA": camera}})

	after := captureSeries(t, registry, camera.Source)
	assert.InDelta(t, 3, after[name+"{reason=routine}"]-before[name+"{reason=routine}"], 0)
	assert.InDelta(t, 1, after[name+"{reason=malformed}"]-before[name+"{reason=malformed}"], 0)
	for _, reason := range []string{"invalid", "too_large"} {
		assert.Contains(t, after, name+"{reason="+reason+"}", "every reason, at 0 too")
		assert.InDelta(t, 0, after[name+"{reason="+reason+"}"]-before[name+"{reason="+reason+"}"], 0)
	}
}

func TestOnServerResponseCountsTheMediaStart(t *testing.T) {
	count := func(method string) float64 {
		var m dto.Metric
		require.NoError(t, Responses.WithLabelValues(method).Write(&m))

		return m.GetCounter().GetValue()
	}
	started, unknown := count(events.RecordingMediaStartedKey), count("unknown")

	OnServerResponse(events.NewRecordingMediaStarted("s1", time.Now()))

	assert.InDelta(t, started+1, count(events.RecordingMediaStartedKey), 0)
	assert.InDelta(t, unknown, count("unknown"), 0)
}
