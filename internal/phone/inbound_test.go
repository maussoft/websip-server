package phone

import "testing"

// What the browser sends is numbered, and on a transport that can lose or
// reorder frames that numbering is the only thing that says where each one
// belongs in the stream going out to the telephone network.
func TestInboundStep(t *testing.T) {
	const dur = 960 // twenty milliseconds of Opus, on the 48 kHz clock

	t.Run("the first frame starts the clock wherever it says", func(t *testing.T) {
		var in inbound
		if skip, ok := in.step(7000, dur); !ok || skip != 0 {
			t.Errorf("skip %d, ok %v", skip, ok)
		}
	})

	t.Run("frames that follow on move nothing", func(t *testing.T) {
		var in inbound
		in.step(1, dur)
		for i := uint32(2); i < 10; i++ {
			if skip, ok := in.step(i, dur); !ok || skip != 0 {
				t.Fatalf("frame %d: skip %d, ok %v", i, skip, ok)
			}
		}
	})

	t.Run("a gap is the time the missing frames took", func(t *testing.T) {
		var in inbound
		in.step(1, dur)
		// Frames 2, 3 and 4 never arrived.
		if skip, ok := in.step(5, dur); !ok || skip != 3*dur {
			t.Errorf("skip %d, ok %v; want %d and true", skip, ok, 3*dur)
		}
		// And the stream carries on from there without a second jump.
		if skip, ok := in.step(6, dur); !ok || skip != 0 {
			t.Errorf("after the gap: skip %d, ok %v", skip, ok)
		}
	})

	t.Run("the missing are measured by the last frame that arrived", func(t *testing.T) {
		var in inbound
		in.step(1, 160) // a twenty millisecond G.711 frame
		if skip, _ := in.step(3, 160); skip != 160 {
			t.Errorf("skip %d, want 160", skip)
		}
	})

	t.Run("a frame that arrives after its successor is dropped", func(t *testing.T) {
		var in inbound
		in.step(1, dur)
		in.step(4, dur)
		if _, ok := in.step(2, dur); ok {
			t.Error("a frame the stream has already moved past was sent anyway")
		}
		if _, ok := in.step(3, dur); ok {
			t.Error("and so was the one after it")
		}
		// The stream is still where the newest frame left it, so what comes
		// next follows on rather than jumping back.
		if skip, ok := in.step(5, dur); !ok || skip != 0 {
			t.Errorf("after the late ones: skip %d, ok %v", skip, ok)
		}
	})

	t.Run("a repeated frame is dropped", func(t *testing.T) {
		var in inbound
		in.step(1, dur)
		in.step(2, dur)
		if _, ok := in.step(2, dur); ok {
			t.Error("the same frame was sent twice")
		}
	})

	t.Run("the wrap at four billion is a step of one", func(t *testing.T) {
		var in inbound
		in.step(0xffffffff, dur)
		if skip, ok := in.step(0, dur); !ok || skip != 0 {
			t.Errorf("skip %d, ok %v; the counter wrapping is not a gap", skip, ok)
		}
	})

	t.Run("a page counting again from a long way back is not a late frame", func(t *testing.T) {
		var in inbound
		in.step(50000, dur)
		// Everything about this says a stream that started over rather than a
		// frame that is late, and reading it the other way is a call that
		// never makes another sound.
		if skip, ok := in.step(1, dur); !ok || skip != 0 {
			t.Errorf("skip %d, ok %v", skip, ok)
		}
	})

	t.Run("a page that reconnects has to say so, being too close to tell", func(t *testing.T) {
		var in inbound
		for i := uint32(1); i <= 500; i++ {
			in.step(i, dur)
		}
		// Ten seconds into a call, a page that rebuilt its audio and numbered
		// it from nothing is five hundred frames behind, which from here is
		// exactly what a late frame looks like.
		if _, ok := in.step(0, dur); ok {
			t.Error("five hundred frames behind was read as a fresh stream")
		}
		// Which is why the socket arriving is what says so, rather than this
		// trying to guess it.
		in.restart()
		if skip, ok := in.step(0, dur); !ok || skip != 0 {
			t.Errorf("after the reconnect: skip %d, ok %v", skip, ok)
		}
		if skip, ok := in.step(1, dur); !ok || skip != 0 {
			t.Errorf("and the frame after it: skip %d, ok %v", skip, ok)
		}
	})

	t.Run("a number that makes no sense is not twenty seconds of silence", func(t *testing.T) {
		var in inbound
		in.step(1, dur)
		// Far too big to be audio that went missing: the page started counting
		// again, or somebody is making things up.
		skip, ok := in.step(1+resync, dur)
		if !ok {
			t.Fatal("the stream stopped at a jump it should have resynchronised on")
		}
		if skip != 0 {
			t.Errorf("the clock jumped %d samples, which is %d seconds of hold music",
				skip, skip/48000)
		}
		// And it carries on from the new number.
		if skip, ok := in.step(2+resync, dur); !ok || skip != 0 {
			t.Errorf("after the resync: skip %d, ok %v", skip, ok)
		}
	})
}
