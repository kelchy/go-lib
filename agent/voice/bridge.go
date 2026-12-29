package voice

import (
	"context"
	"errors"
	"sync"
)

// Media is a frame-based audio transport the project owns: a WebSocket
// to a browser or gateway, an RTP stream, a microphone/speaker pair.
// ReadFrame returns one frame of caller audio in the format given to
// Bridge; WriteFrame plays one frame of agent audio; Flush drops
// queued, unplayed agent audio (barge-in). Implementations should
// unblock when ctx is done.
type Media interface {
	ReadFrame(ctx context.Context) ([]byte, error)
	WriteFrame(ctx context.Context, frame []byte) error
	Flush(ctx context.Context) error
}

// Bridge pumps audio between media and session until ctx is done, the
// media ends, or the session closes. Caller frames are converted from
// mediaFormat to the session input format; agent audio is converted
// back and written in 20 ms frames so Flush can drop at most a frame
// or two of queued speech on barge-in. Transcripts and other events
// are the project's to consume from a second reader only if it wraps
// the session first — Bridge consumes Events itself, so projects that
// need transcripts should pump manually or use OnEvent.
func Bridge(ctx context.Context, media Media, session Session, mediaFormat Format, opts ...BridgeOption) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if media == nil || session == nil {
		return errors.New("voice bridge requires media and session")
	}
	if err := mediaFormat.validate(); err != nil {
		return err
	}
	cfg := bridgeConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- pumpIn(ctx, media, session, mediaFormat)
		cancel()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- pumpOut(ctx, media, session, mediaFormat, cfg.onEvent)
		cancel()
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return nil
}

type bridgeConfig struct {
	onEvent func(Event)
}

// BridgeOption configures Bridge.
type BridgeOption func(*bridgeConfig)

// OnEvent observes every session event Bridge consumes (transcripts,
// tool calls, turn completion) without taking over the pump.
func OnEvent(fn func(Event)) BridgeOption {
	return func(c *bridgeConfig) { c.onEvent = fn }
}

func pumpIn(ctx context.Context, media Media, session Session, mediaFormat Format) error {
	for {
		frame, err := media.ReadFrame(ctx)
		if err != nil {
			return err
		}
		audio, err := Convert(frame, mediaFormat, session.InputFormat())
		if err != nil {
			return err
		}
		if err := session.SendAudio(ctx, audio); err != nil {
			return err
		}
	}
}

func pumpOut(ctx context.Context, media Media, session Session, mediaFormat Format, onEvent func(Event)) error {
	frameBytes := mediaFormat.FrameBytes(20)
	events := session.Events()
	for {
		var event Event
		select {
		case <-ctx.Done():
			return ctx.Err()
		case received, ok := <-events:
			if !ok {
				return nil
			}
			event = received
		}
		if onEvent != nil {
			onEvent(event)
		}
		switch event.Type {
		case EventAudio:
			audio, err := Convert(event.Audio, session.OutputFormat(), mediaFormat)
			if err != nil {
				return err
			}
			for len(audio) > 0 {
				n := frameBytes
				if n > len(audio) {
					n = len(audio)
				}
				if err := media.WriteFrame(ctx, audio[:n]); err != nil {
					return err
				}
				audio = audio[n:]
			}
		case EventInterrupted:
			if err := media.Flush(ctx); err != nil {
				return err
			}
		case EventError:
			if event.Err != nil {
				return event.Err
			}
		case EventClosed:
			return nil
		}
	}
}
