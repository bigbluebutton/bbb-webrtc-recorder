package livekit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/appstats"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/config"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/types"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/webrtc/interfaces"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/webrtc/recorder"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/webrtc/utils"
	"github.com/livekit/media-sdk/jitter"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	log "github.com/sirupsen/logrus"
)

const (
	MimeTypeVP8  MimeType = "video/vp8"
	MimeTypeOpus MimeType = "audio/opus"
	MimeTypeH264 MimeType = "video/h264"
	MimeTypeVP9  MimeType = "video/vp9"
	MimeTypeAV1  MimeType = "video/av1"

	mimeTypeRED = "audio/red"
)

// errUnsupportedCodec fails a start when the primary codec of a requested
// publication is one the recorder cannot write. The requester can match the
// whole text to stop retrying, so the text does not name the codec.
var errUnsupportedCodec = errors.New("unsupported codec")

const (
	TrackKindVideo TrackKind = "video"
	TrackKindAudio TrackKind = "audio"
)

const (
	notFlowingTicker   = time.Millisecond * 100
	flowingTicker      = time.Millisecond * 1000
	tokenTTL           = 24 * time.Hour
	baseSystemMetadata = "{\"bbb_system\": true}"
	// The jitter buffer drops a frame still incomplete this long after its
	// first packet. libwebrtc paces at 1.1x the target rate with
	// transport-wide feedback [1] and lets a VP8 key frame take about 300 ms
	// of that rate [2], so a key frame's packets spread over hundreds of ms,
	// and its pacer queue may reach 2 s [3]. The cost: an unrecoverable video
	// loss holds the track that long, though the track buffer usually
	// requests its key frame much sooner.
	//
	// [1] https://webrtc.googlesource.com/src/+/ac9591c580ac697e7bb604debf8a141b18626204/modules/congestion_controller/goog_cc/goog_cc_network_control.cc#58
	// [2] https://webrtc.googlesource.com/src/+/ac9591c580ac697e7bb604debf8a141b18626204/modules/video_coding/codecs/vp8/libvpx_vp8_encoder.cc#927
	// [3] https://webrtc.googlesource.com/src/+/ac9591c580ac697e7bb604debf8a141b18626204/modules/pacing/pacing_controller.h#92
	videoJitterLatency = 2 * time.Second
	audioJitterLatency = 200 * time.Millisecond
	// A microphone that ends this far behind the wall clock is out of lip
	// sync in the recording.
	mediaClockLagWarning = 200 * time.Millisecond
	// The adapter reports a media start this old, settled or not. A track
	// that pauses inside the recorder's window writes no frame to settle it.
	// Only a frame that arrived in the window can move the start. One age
	// serves both kinds: it allows for the video jitter buffer, which holds
	// frames longer.
	//
	// The jitter buffer holds a frame up to videoJitterLatency after its
	// first packet in sequence. So a frame from the window is written within
	// MediaSpanWindow plus videoJitterLatency, plus how late that packet
	// was. The extra 500 ms covers that lateness. A frame that moves the
	// start back arrived in the new start's window, so this holds from a
	// moved start too.
	//
	// These can still move the start back after it is reported:
	//   - a frame whose first packet is over 500 ms late;
	//   - a frame the builtin VP8 samplebuilder (recorder.useCustomSampler
	//     off) holds behind a gap;
	//   - an Opus frame the samplebuilder holds behind a loss, when the track
	//     pauses before enough packets follow;
	//   - a frame the jitter buffer's timer releases behind a loss, which
	//     waits in the track buffer for the next packet read: a paused track
	//     makes none.
	mediaStartFinal = recorder.MediaSpanWindow + videoJitterLatency + 500*time.Millisecond
	// Each keyframe request also stops LiveKit's NACK repair on the downtrack
	// until it forwards a key frame. Must stay below videoJitterLatency: the
	// key frame the last request brings then follows every loss it suppresses.
	lossKeyframeInterval = time.Second
	// Track readers end when lksdk closes the subscriber peer connection,
	// while the read deadline alone does not end them. This may cause a close
	// call while, e.g., the peer is reconnecting to take way longer than we
	// want. This timeout constrains that wait.
	readersCloseTimeout = 2 * time.Second
)

type MimeType string

type TrackKind string

type pliTracker struct {
	count     int
	timestamp time.Time
}

type trackFlowState struct {
	lastSeqNum uint16
	lastRecvTs time.Time
	isFlowing  bool
}

type LiveKitWebRTC struct {
	m                  sync.Mutex
	ctx                context.Context
	cfg                config.LiveKit
	rec                recorder.Recorder
	room               *lksdk.Room
	remoteTrackPubs    map[string]*lksdk.RemoteTrackPublication
	remoteParticipants map[string]*lksdk.RemoteParticipant
	participantIDs     map[string]string // trackID -> participantID
	roomId             string
	identity           string
	trackIds           []string
	pliStats           map[uint32]pliTracker
	jitterBuffers      map[string]*trackBuffer
	videoBuffers       map[uint32]*trackBuffer // SSRC -> video track buffer
	hasAudio           bool
	hasVideo           bool
	flowState          map[string]*trackFlowState
	flowCallback       func(isFlowing bool, timestamp time.Duration, closed bool)
	mediaStartCallback func(start time.Time)
	trackStats         map[string]*appstats.AdapterTrackStats
	startTs            time.Time
	connStateCallback  func(state utils.ConnectionState)
	rtpWriters         map[string]*recorder.RTPWriter
	// trackID -> trace capture, made by the first openTraceCapture. Not under
	// m: a jitter buffer's loss handler records its keyframe requests with
	// the buffer's lock held, and m and that lock are never held together.
	capturesMu          sync.Mutex
	traceCaptures       map[string]*trackCapture
	traceCapturesClosed bool
	// trackID -> a microphone's media clock, and SSRC -> the same clock,
	// made by prepareTrack. Not under m, so that onRTCP, which lksdk calls
	// for every report, does not wait on the packet intake.
	clocksMu     sync.Mutex
	mediaClocks  map[string]*utils.MediaClock
	clocksBySSRC map[uint32]*utils.MediaClock

	// Flow events wait here, in transition order, for dispatchFlowEvents to
	// deliver them: the callback publishes to Redis, which must not stall the
	// packet intake that takes m. Guarded by m.
	flowEvents      []flowEvent
	flowDispatching bool
	flowDispatched  chan struct{} // closed when the running dispatcher returns
	flowStopped     bool
	// Set once the media start is queued, under m. Read without it on every
	// write, to skip asking the recorder.
	mediaStartQueued atomic.Bool
	// Set from the first reconnect callback of an outage to its end: one
	// outage can report a signal resume and then a full reconnect.
	reconnecting atomic.Bool

	keyframeRequestChan   chan uint32
	requestKeyframeCtx    context.Context
	requestKeyframeCancel context.CancelFunc
	requestKeyframeWg     sync.WaitGroup

	// The track readers. Close waits for them so the frames they still hold
	// reach the recorder before it closes. Readers started after Close began
	// waiting (readersClosed, guarded by m) are not tracked.
	readers       sync.WaitGroup
	readersClosed bool

	pendingSubscriptions map[string]time.Time

	// The MIME types of the requested publications' primary codecs, set by
	// Init, and the codec each track was first subscribed with. Guarded by m.
	codecs      []string
	trackCodecs map[string]*recorder.Codec

	// constraintMu is held from computing a track's quality until it is
	// sent via sendVideoQuality. Taken before m; constraints itself is guarded by m.
	constraintMu sync.Mutex
	constraints  *constraintBook
	// sendVideoQuality sends a track's subscribed quality to LiveKit
	sendVideoQuality func(trackID string, pub *lksdk.RemoteTrackPublication, quality livekit.VideoQuality)
	// setSubscribed asks LiveKit for a publication's track. Unit tests have
	// no signal connection, so they replace it.
	setSubscribed func(pub *lksdk.RemoteTrackPublication) error
}

func NewLiveKitWebRTC(
	ctx context.Context,
	cfg config.LiveKit,
	rec recorder.Recorder,
	roomId string,
	trackIds []string,
) *LiveKitWebRTC {
	requestKeyframeCtx, requestKeyframeCancel := context.WithCancel(ctx)
	sessionID := ctx.Value("session").(string)
	identity := fmt.Sprintf("bbb-webrtc-recorder-%s", sessionID)

	w := &LiveKitWebRTC{
		ctx:                   ctx,
		cfg:                   cfg,
		rec:                   rec,
		roomId:                roomId,
		identity:              identity,
		trackIds:              trackIds,
		remoteTrackPubs:       make(map[string]*lksdk.RemoteTrackPublication),
		pliStats:              make(map[uint32]pliTracker),
		jitterBuffers:         make(map[string]*trackBuffer),
		videoBuffers:          make(map[uint32]*trackBuffer),
		flowState:             make(map[string]*trackFlowState),
		trackStats:            make(map[string]*appstats.AdapterTrackStats),
		participantIDs:        make(map[string]string),
		rtpWriters:            make(map[string]*recorder.RTPWriter),
		startTs:               time.Now(),
		keyframeRequestChan:   make(chan uint32, 100),
		requestKeyframeCtx:    requestKeyframeCtx,
		requestKeyframeCancel: requestKeyframeCancel,
		pendingSubscriptions:  make(map[string]time.Time),
		constraints:           newConstraintBook(cfg.PreferredVideoQuality),
		sendVideoQuality:      sendPubVideoQuality,
		setSubscribed:         subscribePub,
	}

	w.initTrackStats()

	w.requestKeyframeWg.Add(1)
	go w.processKeyframeRequests()

	return w
}

func (w *LiveKitWebRTC) SetConnectionStateCallback(callback func(state utils.ConnectionState)) {
	// Lock the mutex before accessing the callback as it's accessed from multiple goroutines
	w.m.Lock()
	defer w.m.Unlock()

	w.connStateCallback = callback
}

// notifyConnState calls the connection state callback, which a stopping
// session replaces from its own goroutine.
func (w *LiveKitWebRTC) notifyConnState(state utils.ConnectionState) {
	w.m.Lock()
	callback := w.connStateCallback
	w.m.Unlock()

	if callback != nil {
		callback(state)
	}
}

func (w *LiveKitWebRTC) SetFlowCallback(callback func(isFlowing bool, timestamp time.Duration, closed bool)) {
	// Lock the mutex before accessing the callback as it's accessed from multiple goroutines
	w.m.Lock()
	defer w.m.Unlock()

	w.flowCallback = callback
}

// SetMediaStartCallback sets the callback that gets the recording's media
// start once the recorder settles it or once it is mediaStartFinal old:
// see recorder.Recorder's MediaSpan. It comes through the flow callback's
// queue, after the first flowing event.
func (w *LiveKitWebRTC) SetMediaStartCallback(callback func(start time.Time)) {
	w.m.Lock()
	defer w.m.Unlock()

	w.mediaStartCallback = callback
}

func (w *LiveKitWebRTC) Init() error {
	if err := w.validateInitParams(); err != nil {
		return err
	}

	if err := w.connectToRoom(); err != nil {
		return err
	}

	if _, err := w.subscribeToTracks(w.trackIds); err != nil {
		w.Close()

		log.WithField("session", w.ctx.Value("session")).
			WithField("room", w.roomId).
			WithField("identity", w.identity).
			WithField("trackIds", w.trackIds).
			Errorf("Failed to subscribe to tracks: %v", err)
		appstats.OnTrackSubscriptionFailed(err.Error())

		return err
	}

	return nil
}

func (w *LiveKitWebRTC) Close() time.Duration {
	w.stopFlowEvents()
	w.StopConstraints()

	if w.room != nil {
		w.room.Disconnect()
	}

	if w.requestKeyframeCancel != nil {
		w.requestKeyframeCancel()
	}

	w.requestKeyframeWg.Wait()
	w.waitForReaders()

	w.m.Lock()
	for trackID := range w.rtpWriters {
		w.closeRTPDump(trackID, log.WithField("session", w.ctx.Value("session")).WithField("trackID", trackID))
	}

	w.rtpWriters = nil
	w.m.Unlock()

	var duration time.Duration
	if w.rec != nil {
		duration = w.rec.Close()
	}

	// Closing drains the capture queues: only once the recording is final.
	w.closeTraceCaptures()

	return duration
}

func (w *LiveKitWebRTC) GetStats() *appstats.CaptureStats {
	w.m.Lock()

	if len(w.trackIds) == 0 {
		w.m.Unlock()
		return &appstats.CaptureStats{}
	}

	var currentParticipantID string

	if len(w.trackIds) > 0 {
		// All participants have the same participantID for the tracks we are subscribed to
		if pid, ok := w.participantIDs[w.trackIds[0]]; ok {
			currentParticipantID = pid
		}
	}

	remoteTrackPubs := make(map[string]*lksdk.RemoteTrackPublication, len(w.remoteTrackPubs))
	for k, v := range w.remoteTrackPubs {
		remoteTrackPubs[k] = v
	}

	jitterBuffers := make(map[string]*trackBuffer, len(w.jitterBuffers))
	for k, v := range w.jitterBuffers {
		jitterBuffers[k] = v
	}

	pliStats := make(map[uint32]pliTracker, len(w.pliStats))
	for k, v := range w.pliStats {
		pliStats[k] = v
	}

	codecsByTrack := maps.Clone(w.trackCodecs)

	trackStats := make(map[string]appstats.AdapterTrackStats, len(w.trackStats))
	for k, vPtr := range w.trackStats {
		if vPtr != nil {
			trackStats[k] = *vPtr
		}
	}

	var recorderFilePath string
	var recorderRef recorder.Recorder
	if w.rec != nil {
		recorderFilePath = w.rec.GetFilePath()
		recorderRef = w.rec
	}

	constrained, constraintRecords := w.constraints.snapshot(time.Now())

	w.m.Unlock()

	var recStats *types.RecorderStats

	if recorderRef != nil {
		recStats = recorderRef.GetStats()
	} else {
		recStats = &types.RecorderStats{}
	}

	finalAdapterStats := &appstats.CaptureStats{
		RecorderSessionUUID: w.ctx.Value("session").(string),
		RoomID:              w.roomId,
		ParticipantID:       currentParticipantID,
		FileName:            recorderFilePath,
		Tracks:              make(map[string]*appstats.TrackStats),
		Constrained:         constrained,
		Constraints:         constraintRecords,
	}

	for trackID, remoteTrackPub := range remoteTrackPubs {
		// The publication's MIME type, unless the track carries another codec:
		// a RED microphone, or a camera LiveKit sends in its backup codec.
		pubMimeType := remoteTrackPub.MimeType()
		mimeType := pubMimeType
		if c, ok := codecsByTrack[trackID]; ok && !strings.EqualFold(c.MimeType, mimeType) {
			mimeType = livekitMimeType(c.MimeType)
		}

		var bufferStatsData *jitter.BufferStats

		if jb, ok := jitterBuffers[trackID]; ok && jb != nil {
			bufferStatsData = jb.stats()
		} else {
			bufferStatsData = &jitter.BufferStats{}
		}

		// PacketsDropped counts only packets that arrived; missing packets the
		// buffer stopped waiting for are PacketsLost. Both feed the buffer loss
		// metric.
		packetsDropped := bufferStatsData.PacketsDropped + bufferStatsData.PacketsLost

		currentTrackAdapterStats := trackStats[trackID]

		pliCount := 0
		if remoteTrackPub.Kind() == lksdk.TrackKindVideo {
			for _, tracker := range pliStats {
				pliCount += tracker.count
			}
		}
		currentTrackAdapterStats.PLIRequests = pliCount

		source := remoteTrackPub.Source().String()
		finalAdapterStats.Tracks[source] = &appstats.TrackStats{
			Source: source,
			Buffer: &appstats.BufferStatsWrapper{
				PacketsPushed:  bufferStatsData.PacketsPushed,
				PacketsPopped:  bufferStatsData.PacketsPopped,
				PacketsDropped: packetsDropped,
				PaddingPushed:  bufferStatsData.PaddingPushed,
				SamplesPopped:  bufferStatsData.SamplesPopped,
			},
			Adapter:     &currentTrackAdapterStats,
			TrackKind:   string(remoteTrackPub.Kind()),
			MimeType:    mimeType,
			PubMimeType: pubMimeType,
		}

		if clock := w.mediaClock(trackID); clock != nil {
			st := clock.Stats()
			finalAdapterStats.Tracks[source].MediaClock = &st
		}

		if recStats != nil {
			if remoteTrackPub.Kind() == lksdk.TrackKindVideo && recStats.Video != nil {
				finalAdapterStats.Tracks[source].RecorderTrackStats = recStats.Video
			} else if remoteTrackPub.Kind() == lksdk.TrackKindAudio && recStats.Audio != nil {
				finalAdapterStats.Tracks[source].RecorderTrackStats = recStats.Audio
			}
		}
	}
	return finalAdapterStats
}

func (w *LiveKitWebRTC) queueKeyframeRequest(ssrc uint32, reason string) {
	if w.keyframeRequestChan == nil {
		return
	}

	select {
	case w.keyframeRequestChan <- ssrc:
		if w.cfg.TraceCapture.Enabled {
			w.captureKeyframeRequest(ssrc, reason)
		}

		log.WithFields(log.Fields{
			"session": w.ctx.Value("session"),
			"ssrc":    ssrc,
			"reason":  reason,
		}).Trace("Queued keyframe request")
	case <-w.requestKeyframeCtx.Done():
		return
	default:
		return
	}
}

func (w *LiveKitWebRTC) RequestKeyframe() {
	w.m.Lock()
	ssrcsToRequest := make([]uint32, 0, len(w.pliStats))
	for ssrc := range w.pliStats {
		ssrcsToRequest = append(ssrcsToRequest, ssrc)
	}
	w.m.Unlock()

	if len(ssrcsToRequest) > 0 {
		log.WithField("session", w.ctx.Value("session")).
			Tracef("RequestKeyframe: Queuing PLI for SSRCs %v", ssrcsToRequest)
	}

	for _, ssrc := range ssrcsToRequest {
		w.queueKeyframeRequest(ssrc, "direct_request")
	}
}

func (w *LiveKitWebRTC) RequestKeyframeForSSRC(ssrc uint32) {
	if w.room == nil {
		return
	}

	log.WithField("session", w.ctx.Value("session")).
		Tracef("Requesting keyframe for SSRC %d", ssrc)
	requestedKeyframes := 0

	// w.remoteParticipants contain all owners of the tracks we are subscribed to
	for _, participant := range w.remoteParticipants {
		participant.WritePLI(webrtc.SSRC(ssrc))
		requestedKeyframes++
	}

	if requestedKeyframes > 0 {
		log.WithField("session", w.ctx.Value("session")).
			Debugf("Requested %d keyframes for SSRC %d", requestedKeyframes, ssrc)
	}

	w.m.Lock()

	if _, exists := w.pliStats[ssrc]; !exists {
		w.pliStats[ssrc] = pliTracker{count: 0, timestamp: time.Now()}
	}

	newCount := w.pliStats[ssrc].count + 1
	now := time.Now()
	w.pliStats[ssrc] = pliTracker{count: newCount, timestamp: now}

	w.m.Unlock()
}

// KeyframeRequestedSince answers for the video track buffer of ssrc, from
// its own loss reports. While the track flows, the read loop pushes a packet
// at least every PacketReadTimeout.
func (w *LiveKitWebRTC) KeyframeRequestedSince(ssrc uint32, since time.Time) bool {
	w.m.Lock()
	buffer := w.videoBuffers[ssrc]
	w.m.Unlock()

	return buffer != nil && buffer.requestedSince(since, w.cfg.PacketReadTimeout)
}

func (w *LiveKitWebRTC) HasTrack(trackID string) bool {
	w.m.Lock()
	defer w.m.Unlock()

	return slices.Contains(w.trackIds, trackID)
}

func (w *LiveKitWebRTC) Codecs() []string {
	w.m.Lock()
	defer w.m.Unlock()

	return slices.Clone(w.codecs)
}

// trackCodecs returns the lowercase MIME types a publication lists, its
// primary codec first, each once. RED is listed as Opus, which LiveKit
// sends to a subscriber that does not negotiate RED.
func trackCodecs(info *livekit.TrackInfo) []string {
	if info == nil {
		return nil
	}

	var codecs []string
	add := func(mimeType string) {
		mimeType = strings.ToLower(mimeType)
		if mimeType == mimeTypeRED {
			mimeType = string(MimeTypeOpus)
		}
		if mimeType != "" && !slices.Contains(codecs, mimeType) {
			codecs = append(codecs, mimeType)
		}
	}

	add(info.GetMimeType())
	for _, c := range info.GetCodecs() {
		add(c.GetMimeType())
	}

	return codecs
}

// livekitMimeType spells a MIME type as LiveKit signals it ("video/VP8"), so
// that a codec reads the same as in the publication.
func livekitMimeType(mimeType string) string {
	if m := mime.NormalizeMimeType(mimeType); m != mime.MimeTypeUnknown {
		return m.String()
	}

	return mimeType
}

// recordingCodecs returns the format and the codecs the start response
// names. The format must hold every codec the publications list that the
// recorder writes, since LiveKit may send a backup. The response names each
// one's primary.
func recordingCodecs(infos []*livekit.TrackInfo) (recorder.Format, []string) {
	var listed, primaries []string
	for _, info := range infos {
		codecs := trackCodecs(info)
		listed = append(listed, codecs...)
		if len(codecs) > 0 {
			primaries = append(primaries, codecs[0])
		}
	}

	return recorder.FormatFor(listed), primaries
}

// ApplyConstraint caps the video quality of the capture tracks whose
// source c lists, including tracks subscribed later. Idempotent per
// reason: an active reason must be lifted before it can be changed. It
// reports whether it lowered the quality of at least one track.
func (w *LiveKitWebRTC) ApplyConstraint(c types.CaptureConstraint) bool {
	logger := log.WithFields(log.Fields{
		"session":      w.ctx.Value("session"),
		"reason":       c.Reason,
		"videoQuality": c.VideoQuality.String(),
		"sources":      sourceNames(c.Sources),
	})

	if c.Reason == "" || c.VideoQuality < livekit.VideoQuality_LOW || c.VideoQuality > livekit.VideoQuality_HIGH {
		logger.Warn("Ignoring invalid capture constraint")

		return false
	}

	w.constraintMu.Lock()
	defer w.constraintMu.Unlock()

	w.m.Lock()
	ev, noop := w.constraints.apply(c, time.Now())
	pubs := w.constrainedPubs(ev.Tracks)
	w.m.Unlock()

	if noop != "" {
		logger.Debugf("Capture constraint not applied: %s", noop)

		return false
	}

	w.setVideoQualities(pubs, ev.Tracks)
	w.onConstraintApplied(ev, "mid_capture")

	return qualityChanged(ev.Tracks)
}

// LiftConstraint removes the constraint of the given reason and restores
// the quality of the tracks it capped. It reports whether it raised the
// quality of at least one track.
func (w *LiveKitWebRTC) LiftConstraint(reason string) bool {
	w.constraintMu.Lock()
	defer w.constraintMu.Unlock()

	w.m.Lock()
	ev, noop := w.constraints.lift(reason, time.Now())
	pubs := w.constrainedPubs(ev.Tracks)
	w.m.Unlock()

	if noop != "" {
		log.WithField("session", w.ctx.Value("session")).
			WithField("reason", reason).
			Debugf("Capture constraint not lifted: %s", noop)

		return false
	}

	w.setVideoQualities(pubs, ev.Tracks)
	duration := time.Duration(ev.Record.EndTimeMs-ev.Record.StartTimeMs) * time.Millisecond

	for _, tq := range ev.Tracks {
		log.WithFields(log.Fields{
			"session":             w.ctx.Value("session"),
			"reason":              reason,
			"trackId":             tq.TrackID,
			"source":              tq.Source.String(),
			"fromQuality":         tq.From.String(),
			"toQuality":           tq.To.String(),
			"constrainedDuration": duration.String(),
		}).Infof("Capture constraint lifted, video quality %s -> %s after %s", tq.From, tq.To, duration)
	}

	appstats.OnCaptureConstraintLifted(reason)

	return qualityChanged(ev.Tracks)
}

// setSubscribeVideoQuality registers pub into the constraints book and
// computes its target quality at subscription time.
func (w *LiveKitWebRTC) setSubscribeVideoQuality(trackID string, source livekit.TrackSource, pub *lksdk.RemoteTrackPublication) {
	w.constraintMu.Lock()
	defer w.constraintMu.Unlock()

	w.m.Lock()
	w.remoteTrackPubs[trackID] = pub
	quality, events := w.constraints.addTrack(trackID, source, time.Now())
	w.m.Unlock()

	log.WithField("session", w.ctx.Value("session")).
		Debugf("Setting video quality to %s for track %s", quality, trackID)
	w.sendVideoQuality(trackID, pub, quality)

	for _, ev := range events {
		w.onConstraintApplied(ev, "subscribe")
	}
}

// constrainedPubs must be called with m held.
func (w *LiveKitWebRTC) constrainedPubs(tracks []trackQuality) map[string]*lksdk.RemoteTrackPublication {
	pubs := make(map[string]*lksdk.RemoteTrackPublication, len(tracks))

	for _, tq := range tracks {
		if pub, ok := w.remoteTrackPubs[tq.TrackID]; ok {
			pubs[tq.TrackID] = pub
		}
	}

	return pubs
}

// setVideoQualities must be called with constraintMu held and m released:
// SetVideoQuality writes to the signal connection.
func (w *LiveKitWebRTC) setVideoQualities(pubs map[string]*lksdk.RemoteTrackPublication, tracks []trackQuality) {
	for _, tq := range tracks {
		if pub, ok := pubs[tq.TrackID]; ok && tq.From != tq.To {
			w.sendVideoQuality(tq.TrackID, pub, tq.To)
		}
	}
}

func sendPubVideoQuality(_ string, pub *lksdk.RemoteTrackPublication, quality livekit.VideoQuality) {
	// Ignore error - only throws when video quality = OFF which we do not care about
	_ = pub.SetVideoQuality(quality)
}

func (w *LiveKitWebRTC) onConstraintApplied(ev constraintEvent, phase string) {
	for _, tq := range ev.Tracks {
		log.WithFields(log.Fields{
			"session":     w.ctx.Value("session"),
			"reason":      ev.Reason,
			"trackId":     tq.TrackID,
			"source":      tq.Source.String(),
			"fromQuality": tq.From.String(),
			"toQuality":   tq.To.String(),
			"phase":       phase,
		}).Infof("Capture constraint applied, video quality %s -> %s", tq.From, tq.To)
	}

	if ev.Opened {
		appstats.OnCaptureConstrained(ev.Reason, ev.FirstForReason)
	}
}

// StopConstraints closes the constraint intervals still open and makes
// later ApplyConstraint/LiftConstraint calls no-ops, so stats taken after
// it no longer change. Close calls it too; only the first call acts.
func (w *LiveKitWebRTC) StopConstraints() {
	w.m.Lock()
	records := w.constraints.stop(time.Now())
	w.m.Unlock()

	for _, record := range records {
		duration := time.Duration(record.EndTimeMs-record.StartTimeMs) * time.Millisecond

		log.WithFields(log.Fields{
			"session":             w.ctx.Value("session"),
			"reason":              record.Reason,
			"videoQuality":        record.VideoQuality,
			"constrainedDuration": duration.String(),
		}).Infof("Capture stopped while constrained, video quality %s for %s", record.VideoQuality, duration)
		appstats.OnConstrainedCaptureStopped(record.Reason)
	}
}

func (w *LiveKitWebRTC) initTrackStats() {
	for _, trackID := range w.trackIds {
		w.trackStats[trackID] = &appstats.AdapterTrackStats{
			StartTime:         time.Now().Unix(),
			FirstSeqNum:       0,
			LastSeqNum:        0,
			SeqNumWrapArounds: 0,
			PLIRequests:       0,
			RTPReadErrors:     0,
		}
	}
}

func (w *LiveKitWebRTC) subscribeToTracks(trackIds []string) (subscribedTrackPubs map[string]*lksdk.RemoteTrackPublication, err error) {
	subscribedTrackPubs = make(map[string]*lksdk.RemoteTrackPublication)
	remoteParticipants := make(map[string]*lksdk.RemoteParticipant)
	pendingSubscriptions := make(map[string]time.Time)
	var toSubscribe []*lksdk.RemoteTrackPublication

	for _, remoteParticipant := range w.room.GetRemoteParticipants() {
		for _, remoteTrackPublication := range remoteParticipant.TrackPublications() {
			if slices.Contains(trackIds, remoteTrackPublication.SID()) {
				kind := TrackKind(remoteTrackPublication.Kind())

				if kind == TrackKindVideo {
					w.hasVideo = true
					w.rec.SetHasVideo(true)
				} else if kind == TrackKindAudio {
					w.hasAudio = true
					w.rec.SetHasAudio(true)
				}

				if remoteTrackPub, ok := remoteTrackPublication.(*lksdk.RemoteTrackPublication); ok {
					trackSID := remoteTrackPub.SID()
					subscribedTrackPubs[trackSID] = remoteTrackPub
					w.participantIDs[trackSID] = remoteParticipant.Identity()
					remoteParticipants[remoteParticipant.Identity()] = remoteParticipant
					pendingSubscriptions[trackSID] = time.Now()
					toSubscribe = append(toSubscribe, remoteTrackPub)
				}
			}
		}
	}

	w.remoteParticipants = remoteParticipants

	if len(pendingSubscriptions) == 0 {
		return nil, fmt.Errorf("no tracks available")
	}

	// lksdk lists participants and publications from maps. The request's
	// order is the one the start response's codecs follow.
	slices.SortStableFunc(toSubscribe, func(a, b *lksdk.RemoteTrackPublication) int {
		return cmp.Compare(slices.Index(trackIds, a.SID()), slices.Index(trackIds, b.SID()))
	})

	// Before subscribing: the start response reports the file name, and a
	// subscription can set the codec.
	infos := make([]*livekit.TrackInfo, 0, len(toSubscribe))
	for _, pub := range toSubscribe {
		info := pub.TrackInfo()
		if listed := trackCodecs(info); len(listed) > 0 {
			if _, ok := recorder.CodecFor(listed[0]); !ok {
				log.WithField("session", w.ctx.Value("session")).
					Errorf("Unsupported codec: %s is published in %s", pub.SID(), listed[0])

				return nil, errUnsupportedCodec
			}
		}
		infos = append(infos, info)
	}

	format, codecs := recordingCodecs(infos)
	if err := w.rec.SetFormat(format); err != nil {
		return nil, err
	}

	for _, pub := range toSubscribe {
		if err := w.subscribe(pub); err != nil {
			log.WithField("session", w.ctx.Value("session")).
				Errorf("Failed to subscribe to track %s: %v", pub.SID(), err)
			return nil, err
		}
	}

	w.m.Lock()
	maps.Copy(w.remoteTrackPubs, subscribedTrackPubs)
	w.pendingSubscriptions = pendingSubscriptions
	w.codecs = codecs
	w.m.Unlock()

	return subscribedTrackPubs, nil
}

func (w *LiveKitWebRTC) subscribe(track lksdk.TrackPublication) error {
	if pub, ok := track.(*lksdk.RemoteTrackPublication); ok {
		if pub.IsSubscribed() {
			return nil
		}

		log.WithField("session", w.ctx.Value("session")).
			Debugf("Subscribing to track %s", pub.SID())

		if pub.Kind() == lksdk.TrackKindVideo {
			w.setSubscribeVideoQuality(pub.SID(), pub.Source(), pub)
		}

		// Before subscribing, or the first sender reports go unread.
		pub.OnRTCP(w.onRTCP)

		return w.setSubscribed(pub)
	}

	return fmt.Errorf("unsupported track publication type: %T", track)
}

func subscribePub(pub *lksdk.RemoteTrackPublication) error {
	return pub.SetSubscribed(true)
}

func (w *LiveKitWebRTC) updateFlowState(trackID string, seqNum uint16, recvTs time.Time) bool {
	w.m.Lock()
	defer w.m.Unlock()

	state, exists := w.flowState[trackID]

	if !exists {
		state = &trackFlowState{
			lastSeqNum: seqNum,
			lastRecvTs: recvTs,
			isFlowing:  false,
		}
		w.flowState[trackID] = state

		// Only deems something as flowing after at least two packets have been received
		return false
	}

	wasFlowing := state.isFlowing
	state.isFlowing = state.lastSeqNum != seqNum
	state.lastSeqNum = seqNum
	state.lastRecvTs = recvTs

	if state.isFlowing != wasFlowing && w.flowCallback != nil {
		var latestRecvTs time.Time

		for _, s := range w.flowState {
			if s.lastRecvTs.After(latestRecvTs) {
				latestRecvTs = s.lastRecvTs
			}
		}

		w.queueFlowEvent(flowEvent{isFlowing: state.isFlowing, timestamp: latestRecvTs.Sub(w.startTs)})
		log.WithField("session", w.ctx.Value("session")).
			Tracef("Flow state changed for track %s: flowing=%v latestRecvTs=%s",
				trackID, state.isFlowing, latestRecvTs)
	}

	return state.isFlowing
}

type flowEvent struct {
	isFlowing bool
	timestamp time.Duration
	closed    bool
	// mediaStart, if set, makes this a media start event.
	mediaStart time.Time
}

// queueFlowEvent queues e for the flow callback. The caller holds m.
func (w *LiveKitWebRTC) queueFlowEvent(e flowEvent) {
	if w.flowStopped {
		return
	}

	w.flowEvents = append(w.flowEvents, e)

	if !w.flowDispatching {
		w.flowDispatching = true
		w.flowDispatched = make(chan struct{})
		go w.dispatchFlowEvents(w.flowDispatched)
	}
}

// dispatchFlowEvents delivers the queued flow events in order, with m
// released, and returns once the queue is empty. At most one runs at a time.
// It reads the callback at delivery, so the no-op a stopping session installs
// drops what is still queued.
func (w *LiveKitWebRTC) dispatchFlowEvents(dispatched chan<- struct{}) {
	defer close(dispatched)

	for {
		w.m.Lock()
		if w.flowStopped || len(w.flowEvents) == 0 {
			w.flowDispatching = false
			w.m.Unlock()

			return
		}

		e := w.flowEvents[0]
		w.flowEvents = w.flowEvents[1:]
		callback := w.flowCallback
		mediaStartCallback := w.mediaStartCallback
		w.m.Unlock()

		switch {
		case !e.mediaStart.IsZero():
			if mediaStartCallback != nil {
				mediaStartCallback(e.mediaStart)
			}
		case callback != nil:
			callback(e.isFlowing, e.timestamp, e.closed)
		}
	}
}

// queueMediaStart asks the recorder for its span with m released: the
// recorder holds its own lock when it requests a key frame, which takes m.
func (w *LiveKitWebRTC) queueMediaStart() {
	if w.mediaStartQueued.Load() {
		return
	}

	span, ok := w.rec.MediaSpan()
	if !ok || !span.Settled && time.Since(span.Start) < mediaStartFinal {
		return
	}

	w.m.Lock()
	defer w.m.Unlock()

	if w.mediaStartQueued.CompareAndSwap(false, true) {
		w.queueFlowEvent(flowEvent{mediaStart: span.Start})
	}
}

// stopFlowEvents drops the queued flow events and any queued later, and
// waits for an event being delivered, so none reaches the session after it
// returns. The flow callback must not call it: it would wait for itself.
func (w *LiveKitWebRTC) stopFlowEvents() {
	w.m.Lock()
	w.flowStopped = true
	w.flowEvents = nil

	var dispatched chan struct{}
	if w.flowDispatching {
		dispatched = w.flowDispatched
	}
	w.m.Unlock()

	if dispatched != nil {
		<-dispatched
	}
}

func jitterLatencyFor(kind TrackKind) time.Duration {
	if kind == TrackKindVideo {
		return videoJitterLatency
	}

	return audioJitterLatency
}

// registerTrackBuffer wires a track's buffer into the adapter, apart from
// addJitterBuffer so that the writer tests register buffers of their own:
// without the SSRC entry, the writer repeats every request the buffer made.
func (w *LiveKitWebRTC) registerTrackBuffer(trackID string, isVideo bool, ssrcForHandler uint32, buffer *trackBuffer) {
	w.m.Lock()
	w.jitterBuffers[trackID] = buffer

	if isVideo {
		if _, exists := w.pliStats[ssrcForHandler]; !exists {
			w.pliStats[ssrcForHandler] = pliTracker{count: 0, timestamp: time.Now()}
		}
		w.videoBuffers[ssrcForHandler] = buffer
	}
	w.m.Unlock()

	if isVideo {
		if kfr, ok := w.rec.(interface {
			SetKeyframeRequester(interfaces.KeyframeRequester)
		}); ok {
			kfr.SetKeyframeRequester(w)
		}
	}
}

func (w *LiveKitWebRTC) onTrackSubscribed(
	track subscribedTrack,
	pub *lksdk.RemoteTrackPublication,
	rp *lksdk.RemoteParticipant,
) {
	w.observeSubscription(pub.SID())
	trackID := pub.SID()
	trackKind := TrackKind(pub.Kind())
	isVideo := trackKind == TrackKindVideo
	clockRate := track.Codec().ClockRate
	mimeType := MimeType(strings.ToLower(track.Codec().MimeType))

	log.WithField("session", w.ctx.Value("session")).
		Infof("Subscribed to track %s source=%s kind=%s mime=%s clockRate=%d participant=%s ssrc=%d",
			trackID, pub.Source(), trackKind, mimeType, clockRate, rp.Identity(), track.SSRC())

	codec, ok := recorder.CodecFor(string(mimeType))
	if !ok {
		log.WithField("session", w.ctx.Value("session")).
			Errorf("Unsupported codec: %s", mimeType)
		w.notifyConnState(utils.ConnectionStateFailed)

		return
	}

	if !w.acceptCodec(trackID, trackKind, codec) {
		return
	}

	if w.cfg.WriteRTPDump {
		w.openRTPDump(trackID)
	}

	w.m.Lock()
	w.remoteTrackPubs[trackID] = pub
	w.participantIDs[trackID] = rp.Identity()

	// Ensure remoteParticipants map is initialized - might be a thing if autoSubscribe is true
	if w.remoteParticipants == nil {
		w.remoteParticipants = make(map[string]*lksdk.RemoteParticipant)
	}

	w.remoteParticipants[rp.Identity()] = rp
	w.m.Unlock()

	var ssrcForHandler uint32

	if track != nil {
		ssrcForHandler = uint32(track.SSRC())
	}

	buffer := w.addJitterBuffer(trackID, codec, jitterLatencyFor(trackKind), ssrcForHandler, isVideo && track != nil)

	info := trackInfo{
		id:      trackID,
		kind:    trackKind,
		mime:    mimeType,
		codec:   codec,
		source:  pub.Source().String(),
		ssrc:    ssrcForHandler,
		pubMime: pub.MimeType(),
	}
	w.prepareTrack(info, clockRate)

	appstats.OnTrackRecordingStarted(string(trackKind), string(mimeType), pub.Source().String())

	w.startReader(track, info, buffer)
}

// acceptCodec reports whether the packets of trackID, subscribed with codec,
// may go to the recorder, and sets a video codec there. A codec regression
// subscribes a track again with another codec, which is refused. The refusal
// reports no connection state: EOF on the first reader already ends the
// session, and the requester retries with a new file. A codec the
// recording's format cannot hold fails the connection.
func (w *LiveKitWebRTC) acceptCodec(trackID string, kind TrackKind, codec *recorder.Codec) bool {
	logger := log.WithField("session", w.ctx.Value("session")).WithField("trackID", trackID)

	w.m.Lock()
	if w.trackCodecs == nil {
		w.trackCodecs = map[string]*recorder.Codec{}
	}
	first, seen := w.trackCodecs[trackID]
	if !seen {
		w.trackCodecs[trackID] = codec
	}
	w.m.Unlock()

	if seen && first != codec {
		logger.Warnf("Not recording track %s subscribed again with %s: it started with %s",
			trackID, codec.MimeType, first.MimeType)

		return false
	}

	if kind != TrackKindVideo {
		return true
	}

	// With m released: the recorder takes its own lock first.
	if err := w.rec.SetVideoCodec(codec); err != nil {
		logger.Errorf("Cannot record track %s: %v", trackID, err)
		w.notifyConnState(utils.ConnectionStateFailed)

		return false
	}

	return true
}

// waitForReaders waits up to readersCloseTimeout for the track readers to end.
func (w *LiveKitWebRTC) waitForReaders() {
	w.m.Lock()
	w.readersClosed = true
	w.m.Unlock()

	done := make(chan struct{})
	go func() {
		w.readers.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(readersCloseTimeout):
		log.WithField("session", w.ctx.Value("session")).
			Warnf("Track readers still running %s after the room disconnected", readersCloseTimeout)
	}
}

func (w *LiveKitWebRTC) startReader(src trackSource, info trackInfo, buffer *trackBuffer) {
	w.m.Lock()
	tracked := !w.readersClosed
	if tracked {
		w.readers.Add(1)
	}
	w.m.Unlock()

	go func() {
		if tracked {
			defer w.readers.Done()
		}

		w.readTrack(src, info, buffer)
	}()
}

// prepareTrack is onTrackSubscribed's setup of a registered track for
// readTrack, kept apart so that the trace capture and replay tests go
// through it.
func (w *LiveKitWebRTC) prepareTrack(info trackInfo, clockRate uint32) {
	if w.cfg.TraceCapture.Enabled {
		w.openTraceCapture(info, clockRate)
	}

	// Screen-share audio keeps its timestamps: the clock was built and
	// checked for microphones, whose senders lose captured audio.
	if info.kind == TrackKindAudio && strings.EqualFold(info.source, livekit.TrackSource_MICROPHONE.String()) {
		w.addMediaClock(info, clockRate)
	}
}

// addMediaClock gives microphone track info a new media clock, found by its
// track ID and SSRC. The clock measures even with livekit.audioClockSync off,
// for the stats.
func (w *LiveKitWebRTC) addMediaClock(info trackInfo, clockRate uint32) {
	logger := log.WithField("session", w.ctx.Value("session")).WithField("trackID", info.id)
	clock := utils.NewMediaClock(clockRate, w.cfg.AudioClockSync, logger)

	w.clocksMu.Lock()
	defer w.clocksMu.Unlock()

	if w.mediaClocks == nil {
		w.mediaClocks = map[string]*utils.MediaClock{}
		w.clocksBySSRC = map[uint32]*utils.MediaClock{}
	}

	// A track subscribed again gets a new clock, which its old SSRC must
	// not reach.
	if old := w.mediaClocks[info.id]; old != nil {
		for ssrc, c := range w.clocksBySSRC {
			if c == old {
				delete(w.clocksBySSRC, ssrc)
			}
		}
	}

	w.mediaClocks[info.id] = clock
	w.clocksBySSRC[info.ssrc] = clock
}

func (w *LiveKitWebRTC) mediaClock(trackID string) *utils.MediaClock {
	w.clocksMu.Lock()
	defer w.clocksMu.Unlock()

	return w.mediaClocks[trackID]
}

// onRTCP takes the RTCP packets lksdk reads for a subscribed track, on
// lksdk's goroutine: a sender report goes to the media clock and the trace
// of the track with its SSRC.
func (w *LiveKitWebRTC) onRTCP(p rtcp.Packet) {
	sr, ok := p.(*rtcp.SenderReport)
	if !ok {
		return
	}

	w.clocksMu.Lock()
	clock := w.clocksBySSRC[sr.SSRC]
	w.clocksMu.Unlock()

	if clock != nil {
		clock.SenderReport(sr.NTPTime, sr.RTPTime, time.Now())
	}

	w.captureSenderReport(sr)
}

// trackFilePath is <base>.<trackID><suffix> next to the recording at
// recordingPath, with any character of trackID unsafe in a file name replaced.
func trackFilePath(recordingPath, trackID, suffix string) string {
	safeID := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		default:
			return '_'
		}
	}, trackID)

	return strings.TrimSuffix(recordingPath, filepath.Ext(recordingPath)) + "." + safeID + suffix
}

// openRTPDump starts trackID's rtpdump file, <base>.<trackID>.rtp next to
// the recording, for readTrack to write the track's packets to.
func (w *LiveKitWebRTC) openRTPDump(trackID string) {
	logger := log.WithField("session", w.ctx.Value("session")).WithField("trackID", trackID)

	// A track subscribed again reuses the path: its earlier dump must stop
	// writing before the file is truncated.
	w.m.Lock()
	w.closeRTPDump(trackID, logger)
	w.m.Unlock()

	rtpPath := trackFilePath(w.rec.GetFilePath(), trackID, ".rtp")
	rtpWriter, err := recorder.NewRTPWriter(rtpPath, net.IP{0, 0, 0, 0}, 0)

	if err != nil {
		logger.Errorf("Failed to create RTP writer for track %s: %v", trackID, err)

		return
	}

	w.m.Lock()
	// A subscription can land after Close, which disconnects the room but
	// not the pion OnTrack goroutines already running.
	if w.rtpWriters == nil {
		w.m.Unlock()
		_ = rtpWriter.Close()

		return
	}
	w.closeRTPDump(trackID, logger)
	w.rtpWriters[trackID] = rtpWriter
	w.m.Unlock()

	logger.Infof("RTP dump enabled for track %s to %s", trackID, rtpPath)
}

// closeRTPDump closes and forgets trackID's rtpdump writer, if any. Call it
// with w.m held.
func (w *LiveKitWebRTC) closeRTPDump(trackID string, logger *log.Entry) {
	writer, ok := w.rtpWriters[trackID]
	if !ok {
		return
	}

	delete(w.rtpWriters, trackID)

	if err := writer.Close(); err != nil {
		logger.Warnf("Failed to close rtp writer for track %s: %v", trackID, err)
	}
}

// watchFlow marks the track not flowing once a tick finds no media packet
// read since the previous one, until done is closed.
func (w *LiveKitWebRTC) watchFlow(trackID string, done <-chan struct{}) {
	ticker := time.NewTicker(notFlowingTicker)
	var lastSeqNum uint16
	for {
		select {
		case <-done:
			ticker.Stop()

			return
		case <-ticker.C:
			var currentSeqNum uint16
			var currentRecvTs time.Time
			var isFlowing bool
			var staleSeqNum bool

			w.m.Lock()
			state, exists := w.flowState[trackID]

			if exists {
				currentSeqNum = state.lastSeqNum
				currentRecvTs = state.lastRecvTs
				isFlowing = state.isFlowing
				staleSeqNum = currentSeqNum == lastSeqNum
			}
			w.m.Unlock()

			if staleSeqNum {
				isFlowing = w.updateFlowState(trackID, currentSeqNum, currentRecvTs)
			}

			if isFlowing {
				ticker.Reset(flowingTicker)
			} else {
				ticker.Reset(notFlowingTicker)
			}

			w.queueMediaStart()
			lastSeqNum = currentSeqNum
		}
	}
}

// logTrackStopped logs the end of info's track, with its media clock if it
// has one, and a warning when the track ended well behind the wall clock.
func (w *LiveKitWebRTC) logTrackStopped(info trackInfo) {
	logger := log.WithField("session", w.ctx.Value("session")).
		WithField("trackID", info.id).
		WithField("source", info.source).
		WithField("kind", info.kind).
		WithField("mime", info.mime).
		WithField("ssrc", info.ssrc)

	clock := w.mediaClock(info.id)
	if clock == nil {
		logger.Info("Track recording stopped")

		return
	}

	st := clock.Stats()
	// The fields carry the stats file's names, so that one search finds both.
	logger = logger.WithField("rateRatio", fmt.Sprintf("%.4f", st.RateRatio)).
		WithField("rtpDurationMs", st.RTPDurationMs).
		WithField("arrivalDurationMs", st.ArrivalDurationMs).
		WithField("senderReports", st.SenderReports).
		WithField("reportedDriftMs", st.ReportedDriftMs).
		WithField("insertedGaps", st.InsertedGaps).
		WithField("insertedGapMs", st.InsertedGapMs).
		WithField("realignments", st.Realignments).
		WithField("realignedMs", st.RealignedMs).
		WithField("givenBackMs", st.GivenBackMs).
		WithField("senderReportsIgnored", st.SenderReportsIgnored).
		WithField("senderClockSteps", st.SenderClockSteps).
		WithField("lagMs", st.LagMs).
		WithField("maxLagMs", st.MaxLagMs)
	logger.Info("Track recording stopped")

	if st.LagMs >= mediaClockLagWarning.Milliseconds() {
		logger.Warn("Microphone ended behind the wall clock by its packets' arrival (lagMs); reportedDriftMs is the sender's own drift")
	}
}

// trackSource is the part of *webrtc.TrackRemote the read loop uses.
type trackSource interface {
	ReadRTP() (*rtp.Packet, interceptor.Attributes, error)
	SetReadDeadline(time.Time) error
	// Codec is the codec of the last packet's payload type: pion changes it
	// when a packet comes with another payload type.
	Codec() webrtc.RTPCodecParameters
}

// subscribedTrack is the part of *webrtc.TrackRemote onTrackSubscribed uses.
type subscribedTrack interface {
	trackSource
	SSRC() webrtc.SSRC
}

type trackInfo struct {
	id     string
	kind   TrackKind
	mime   MimeType // the negotiated codec's, lowercased
	codec  *recorder.Codec
	source string
	ssrc   uint32
	// The publication's MIME type as LiveKit signals it ("video/VP8"), which
	// the read-error metric carries.
	pubMime string
}

// readTrack feeds the recorder from src until the track ends, then closes
// buffer and reports the connection closed, or failed on a panic.
func (w *LiveKitWebRTC) readTrack(src trackSource, info trackInfo, buffer *trackBuffer) {
	defer buffer.close()

	w.capturesMu.Lock()
	capture := w.traceCaptures[info.id]
	w.capturesMu.Unlock()

	if capture != nil {
		// Closing drains the capture's queue: only once the track is reported.
		defer capture.close()
	}

	defer func() {
		appstats.OnTrackRecordingStopped(string(info.kind), string(info.mime), info.source)
		w.logTrackStopped(info)

		// If a panic occurs, notify the connection state callback as failed so clients can retry/handle it
		if err := recover(); err != nil {
			log.WithField("session", w.ctx.Value("session")).
				WithField("error", err).
				WithField("stack", string(debug.Stack())).
				Error("Panic detected in LiveKit packet processing, emit failed state")

			w.notifyConnState(utils.ConnectionStateFailed)
		} else {
			w.notifyConnState(utils.ConnectionStateClosed)
		}
	}()

	flowCheckDone := make(chan struct{})
	defer close(flowCheckDone)
	go w.watchFlow(info.id, flowCheckDone)

	w.m.Lock()
	rtpWriter, rtpWriterExists := w.rtpWriters[info.id]
	w.m.Unlock()

	writePackets := func(released []bufferSample) {
		for _, s := range released {
			// A sample tells the recorder where padding was, also for a codec
			// that takes packets one at a time.
			if info.kind == TrackKindVideo {
				w.rec.PushVideoSample(videoSampleOf(s))

				continue
			}

			for _, p := range s.packets {
				w.rec.PushAudioAt(p.Packet, p.ReceivedAt)
			}
		}

		w.queueMediaStart()
		w.processPacketStats(info.id, packetsOf(packetsIn(released)))
	}

	// No later packet will release the frames the jitter buffer still holds.
	flush := func() {
		if tail := buffer.flushSamples(); len(tail) > 0 {
			writePackets(tail)
		}
	}

	push := w.packetPusher(info.id, buffer)
	var payloadType uint8
	started := false

	for {
		readDeadline := time.Now().Add(w.cfg.PacketReadTimeout)
		// The error is ignored: without the track's stream, ReadRTP fails
		// too, and handleReadRTPError handles that.
		_ = src.SetReadDeadline(readDeadline)
		packet, attrs, err := src.ReadRTP()

		if capture != nil {
			capture.observe(packet, attrs, err)
		}

		if err != nil {
			if procErr := w.handleReadRTPError(err, info); procErr != nil {
				if procErr == io.EOF {
					log.WithField("session", w.ctx.Value("session")).
						Infof("%s track=%s stopped", livekitMimeType(string(info.mime)), info.id)
					flush()
				} else {
					log.WithField("session", w.ctx.Value("session")).
						Errorf("Unexpected error handling RTP packet from track %s: %v", info.id, procErr)
					// TODO this should be a panic-like situation
				}

				return
			}
		}

		if packet == nil {
			continue
		}

		// This check is a defence: LiveKit ends a Go SDK subscriber's track
		// rather than change its codec in place. The recording cannot change
		// codec, so the track ends here and the requester starts a new
		// recording. pion gives RTX packets the media payload type.
		if started && packet.PayloadType != payloadType {
			mimeType := src.Codec().MimeType
			if !strings.EqualFold(mimeType, string(info.mime)) {
				log.WithField("session", w.ctx.Value("session")).
					WithField("trackID", info.id).
					Warnf("Track %s changed codec from %s to %s: not recording it further", info.id, info.mime, mimeType)
				flush()

				return
			}
		}
		payloadType, started = packet.PayloadType, true

		if rtpWriterExists {
			if err := rtpWriter.WriteRTP(packet); err != nil {
				log.WithField("session", w.ctx.Value("session")).
					WithField("trackID", info.id).
					Warnf("failed to write RTP packet for track %s: %v", info.id, err)
			}
		}

		packets := push(packet)

		if len(packets) == 0 {
			continue
		}

		writePackets(packets)
	}
}

// packetPusher returns the push the read loop hands trackID's packets to.
// The flow state follows their arrival, not buffer's release: the SFU stamps
// the recording's start when the first flowing event reaches it, and buffer
// can hold a video frame, and the frames behind it, for its whole latency.
// Padding, which LiveKit sends a Go subscriber's video until its first key
// frame, is not media arriving, nor is a duplicate. LiveKit 1.13.5 to 1.13.9
// give that padding a 255-byte payload, so only its padding bit tells it apart.
// A microphone's media clock also needs the arrival, so it moves the
// timestamps here, after the trace and the RTP dump took the sender's. The
// recorder gets each packet with this arrival, to time the media.
func (w *LiveKitWebRTC) packetPusher(trackID string, buffer *trackBuffer) func(*rtp.Packet) []bufferSample {
	var arrived seqWindow
	clock := w.mediaClock(trackID)

	return func(packet *rtp.Packet) []bufferSample {
		now := time.Now()
		if !packet.Padding && len(packet.Payload) > 0 && !arrived.duplicate(packet.SequenceNumber) {
			w.updateFlowState(trackID, packet.SequenceNumber, now)
		}

		if clock != nil && !packet.Padding {
			packet.Timestamp = clock.Timestamp(packet.Timestamp, packet.SequenceNumber, now)
		}

		return buffer.pushSamples(packet, now)
	}
}

func videoSampleOf(s bufferSample) recorder.VideoSample {
	v := recorder.VideoSample{Packets: make([]recorder.ArrivedPacket, 0, len(s.packets)), Follows: s.follows}
	for _, p := range s.packets {
		v.Packets = append(v.Packets, recorder.ArrivedPacket{Packet: p.Packet, At: p.ReceivedAt})
	}

	return v
}

// addJitterBuffer creates and registers the jitter buffer of trackID. m and
// a buffer's lock are never held together, and the buffer calls its loss
// handler with its lock held, also on its timer goroutine outside the read
// loop's recover, so the handler only queues the keyframe request.
func (w *LiveKitWebRTC) addJitterBuffer(
	trackID string,
	codec *recorder.Codec,
	latency time.Duration,
	ssrc uint32,
	requestKeyframes bool,
) *trackBuffer {
	buffer := newTrackBuffer(codec, latency, lossKeyframeInterval, func() {
		if requestKeyframes {
			w.queueKeyframeRequest(ssrc, "packet_drop")
		}
	})

	w.registerTrackBuffer(trackID, requestKeyframes, ssrc, buffer)

	return buffer
}

func (w *LiveKitWebRTC) observeSubscription(trackID string) {
	w.m.Lock()
	defer w.m.Unlock()

	if startTime, ok := w.pendingSubscriptions[trackID]; ok && !startTime.IsZero() {
		duration := time.Since(startTime)
		appstats.ObserveLiveKitSubscribeDuration(duration)
		delete(w.pendingSubscriptions, trackID)
	}
}

func (w *LiveKitWebRTC) trackReadErrorStats(err error, info trackInfo) {
	if err != io.EOF {
		appstats.OnRTPReadError(info.source, string(info.kind), info.pubMime, err.Error())
		w.m.Lock()
		w.trackStats[info.id].RTPReadErrors++
		w.m.Unlock()
	}
}

func (w *LiveKitWebRTC) handleReadRTPError(err error, info trackInfo) error {
	trackID := info.id
	var netErr net.Error

	// Other tracks add their entries concurrently.
	w.m.Lock()
	var flowState *trackFlowState
	if state, ok := w.flowState[trackID]; ok {
		snapshot := *state
		flowState = &snapshot
	}
	w.m.Unlock()

	log.WithField("session", w.ctx.Value("session")).
		Tracef("Error reading RTP packet from track %s: %+v", trackID, err)
	w.trackReadErrorStats(err, info)

	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		// If the flow state is nil, it means the track is not being tracked yet,
		// so it's not flowing - skip
		if flowState == nil || !flowState.isFlowing {
			return nil
		}

		log.WithField("session", w.ctx.Value("session")).
			Warnf("Network error reading RTP packet from track %s: %v", trackID, err)
		// Update the flow state to indicate the track is not flowing. Nothing much
		// else we can do here.
		w.updateFlowState(trackID, flowState.lastSeqNum, flowState.lastRecvTs)

	case err.Error() == "buffer too small":
		log.WithField("session", w.ctx.Value("session")).
			Warnf("Buffer too small reading RTP packet from track %s", trackID)

	case err.Error() == "EOF" || err == io.EOF:
		log.WithField("session", w.ctx.Value("session")).
			Infof("%s track stopped", livekitMimeType(string(info.mime)))
		return err

	default:
		log.WithField("session", w.ctx.Value("session")).
			Errorf("Unexpected error handling RTP packet from track %s: %v", trackID, err)

		return err
	}

	return nil
}

func (w *LiveKitWebRTC) processPacketStats(trackID string, packets []*rtp.Packet) {
	w.m.Lock()
	defer w.m.Unlock()

	firstPacket := packets[0]
	lastPacket := packets[len(packets)-1]
	stats := w.trackStats[trackID]

	// This method receives packets from unforced jitter buffer packet pops, which means they're
	// properly ordered. Check is simpler this way. TODO review gaps larger than 2^16/2
	if lastPacket.SequenceNumber < firstPacket.SequenceNumber ||
		firstPacket.SequenceNumber < stats.LastSeqNum {
		stats.SeqNumWrapArounds++
	}

	stats.LastSeqNum = lastPacket.SequenceNumber

	log.WithField("session", w.ctx.Value("session")).
		Tracef("Processed packet batch for track %s: lastSeqNum: %d, firstSeqNum: %d, wraparound: %d, firstPacket: %d, lastPacket: %d",
			trackID, stats.LastSeqNum, stats.FirstSeqNum, stats.SeqNumWrapArounds, firstPacket.SequenceNumber, lastPacket.SequenceNumber)
}

func (w *LiveKitWebRTC) onTrackUnsubscribed(
	track *webrtc.TrackRemote,
	pub *lksdk.RemoteTrackPublication,
	rp *lksdk.RemoteParticipant,
) {
	if !w.HasTrack(pub.SID()) {
		return
	}

	trackID := pub.SID()
	trackKind := TrackKind(pub.Kind())

	w.m.Lock()

	if stats, ok := w.trackStats[trackID]; ok {
		stats.EndTime = time.Now().Unix()
	}

	w.m.Unlock()

	log.WithField("session", w.ctx.Value("session")).
		Infof("Unsubscribed from track %s source=%s kind=%s participant=%s ssrc=%d",
			trackID, pub.Source(), trackKind, rp.Identity(), track.SSRC())
}

func (w *LiveKitWebRTC) onTrackSubscriptionFailed(
	trackID string,
	rp *lksdk.RemoteParticipant,
) {
	if !w.HasTrack(trackID) {
		return
	}

	w.notifyConnState(utils.ConnectionStateFailed)

	log.WithField("session", w.ctx.Value("session")).
		WithField("room", w.roomId).
		WithField("identity", w.identity).
		WithField("trackID", trackID).
		Errorf("Track subscription failed")
	appstats.OnTrackSubscriptionFailed("livekit_failure")
}

func (w *LiveKitWebRTC) onTrackUnpublished(
	pub *lksdk.RemoteTrackPublication,
	rp *lksdk.RemoteParticipant,
) {
	trackID := pub.SID()

	if !w.HasTrack(trackID) {
		return
	}

	log.WithField("session", w.ctx.Value("session")).
		WithField("room", w.roomId).
		WithField("identity", w.identity).
		WithField("trackID", trackID).
		Infof("Track unpublished")
}

func (w *LiveKitWebRTC) onTrackUnmuted(
	pub lksdk.TrackPublication,
	p lksdk.Participant,
) {
	trackID := pub.SID()

	// Only track mute/unmute events for tracks we're *subscribed* to
	if !w.hasRemoteTrackPub(trackID) {
		return
	}

	log.WithField("session", w.ctx.Value("session")).
		Infof("Track unmuted: %s", trackID)
}

func (w *LiveKitWebRTC) onTrackMuted(
	pub lksdk.TrackPublication,
	p lksdk.Participant,
) {
	trackID := pub.SID()

	// Only track mute/unmute events for tracks we're *subscribed* to
	if !w.hasRemoteTrackPub(trackID) {
		return
	}

	log.WithField("session", w.ctx.Value("session")).
		Infof("Track muted: %s", trackID)
}

func (w *LiveKitWebRTC) hasRemoteTrackPub(trackID string) bool {
	w.m.Lock()
	defer w.m.Unlock()

	_, exists := w.remoteTrackPubs[trackID]

	return exists
}

func (w *LiveKitWebRTC) onDisconnected(reason lksdk.DisconnectionReason) {
	log.WithField("session", w.ctx.Value("session")).
		WithField("room", w.roomId).
		WithField("identity", w.identity).
		Infof("Disconnected from LiveKit room reason=%v", reason)

	state := utils.NormalizeLiveKitDisconnectReason(reason)
	w.notifyConnState(state)

	// If this is a terminal state, also notify via flow callback, after the
	// transitions already queued.
	if state.IsTerminalState() {
		w.m.Lock()
		w.queueFlowEvent(flowEvent{isFlowing: false, timestamp: time.Since(w.startTs), closed: true})
		w.m.Unlock()
	}
}

func (w *LiveKitWebRTC) onReconnecting() {
	if !w.reconnecting.CompareAndSwap(false, true) {
		return
	}

	log.WithField("session", w.ctx.Value("session")).
		WithField("room", w.roomId).
		WithField("identity", w.identity).
		Warn("Reconnecting to LiveKit room")
	appstats.OnParticipantReconnecting()
}

func (w *LiveKitWebRTC) onReconnected() {
	w.reconnecting.Store(false)
	log.WithField("session", w.ctx.Value("session")).
		WithField("room", w.roomId).
		WithField("identity", w.identity).
		Info("Reconnected to LiveKit room")
	appstats.OnParticipantReconnected()
}

func (w *LiveKitWebRTC) validateInitParams() error {
	if w.connStateCallback == nil {
		return fmt.Errorf("connStateCallback is not set")
	}

	if w.flowCallback == nil {
		return fmt.Errorf("flowCallback is not set")
	}

	if w.rec == nil {
		return fmt.Errorf("recorder is not set")
	}

	return nil
}

func (w *LiveKitWebRTC) processKeyframeRequests() {
	defer w.requestKeyframeWg.Done()

	for {
		select {
		case ssrc, ok := <-w.keyframeRequestChan:
			if !ok {
				log.WithField("session", w.ctx.Value("session")).Debug("Keyframe request channel closed, processor shutting down.")
				return
			}
			log.WithField("session", w.ctx.Value("session")).Tracef("Processing PLI request for SSRC %d from channel", ssrc)
			// Locks
			w.RequestKeyframeForSSRC(ssrc)
		case <-w.requestKeyframeCtx.Done():
			log.WithField("session", w.ctx.Value("session")).Debug("Keyframe request processor shutting down due to context cancellation.")
			return
		}
	}
}

func (w *LiveKitWebRTC) connectToRoom() error {
	token, err := w.buildRecorderToken(w.roomId, w.identity)

	if err != nil {
		return fmt.Errorf("failed to build recorder token: %w", err)
	}

	log.WithField("session", w.ctx.Value("session")).
		WithField("room", w.roomId).
		WithField("identity", w.identity).
		Debugf("Connecting to LiveKit room")

	connectStart := time.Now()
	room, err := lksdk.ConnectToRoomWithToken(w.cfg.Host, token,
		&lksdk.RoomCallback{
			ParticipantCallback: lksdk.ParticipantCallback{
				OnTrackSubscribed: func(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
					w.onTrackSubscribed(track, pub, rp)
				},
				OnTrackUnsubscribed:       w.onTrackUnsubscribed,
				OnTrackUnpublished:        w.onTrackUnpublished,
				OnTrackUnmuted:            w.onTrackUnmuted,
				OnTrackMuted:              w.onTrackMuted,
				OnTrackSubscriptionFailed: w.onTrackSubscriptionFailed,
			},
			OnDisconnectedWithReason: w.onDisconnected,
			OnReconnecting:           w.onReconnecting,
			OnSignalReconnecting:     w.onReconnecting,
			OnReconnected:            w.onReconnected,
		},
		lksdk.WithAutoSubscribe(false),
	)
	appstats.ObserveLiveKitConnectDuration(time.Since(connectStart))

	if err != nil {
		w.Close()
		return fmt.Errorf("failed to connect to LiveKit room: %w", err)
	}

	w.room = room
	log.WithField("session", w.ctx.Value("session")).
		WithField("room", w.roomId).
		WithField("identity", w.identity).
		Infof("Connected to LiveKit room")

	return nil
}

func (w *LiveKitWebRTC) buildRecorderToken(roomName string, identity string) (string, error) {
	f := false
	t := true
	grant := &auth.VideoGrant{
		RoomJoin:       true,
		Room:           roomName,
		CanSubscribe:   &t,
		CanPublish:     &f,
		CanPublishData: &f,
		Hidden:         true,
		Recorder:       true,
	}

	at := auth.NewAccessToken(w.cfg.APIKey, w.cfg.APISecret).
		SetVideoGrant(grant).
		SetIdentity(identity).
		SetKind(livekit.ParticipantInfo_EGRESS).
		SetValidFor(tokenTTL).
		SetMetadata(baseSystemMetadata)

	return at.ToJWT()
}
