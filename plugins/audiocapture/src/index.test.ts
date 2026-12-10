import { afterEach, describe, expect, it } from "bun:test";
import { fakeGo } from "../../fake-go.ts";
import {
  AudioCaptureError,
  PRESETS,
  float32ToPCM16,
  listDevices,
  pcm16ToFloat32,
  recordToFile,
  startCapture,
  type AudioLevel,
} from "./index.ts";

let cleanup: (() => void) | undefined;

afterEach(() => {
  cleanup?.();
  cleanup = undefined;
});

function pcm16B64(values: number[]): string {
  const arr = new Int16Array(values);
  return Buffer.from(arr.buffer, arr.byteOffset, arr.byteLength).toString("base64");
}

describe("@mygo-plugins/audiocapture", () => {
  it("lists native audio devices", async () => {
    const go = fakeGo({
      "plugin:audiocapture.Devices": () => [
        { id: "mic-1", name: "Built-in Mic", kind: "microphone", channels: 1, sampleRate: 48000, isDefault: true },
        { id: "system", name: "System Audio", kind: "system", channels: 2, sampleRate: 48000, isDefault: true },
      ],
    });
    cleanup = go.uninstall;

    const devs = await listDevices();
    expect(devs).toHaveLength(2);
    expect(devs[0]!.name).toBe("Built-in Mic");
    expect(devs[1]!.kind).toBe("system");
  });

  it("streams PCM16 chunks, levels, VAD events, and controls", async () => {
    const controls: unknown[] = [];
    const go = fakeGo({
      "plugin:audiocapture.Start": async (c) => {
        c.send(1, { type: "ready", id: "sess-1", format: PRESETS.speech });
        c.send(1, { type: "speech-start", positionMs: 20, speaking: true });
        c.send(1, {
          type: "audio",
          pcm16: pcm16B64([16384, -16384, 0, 32767]),
          level: { peak: 1, rms: 0.6, peakDB: 0, rmsDB: -4.4, clipped: true },
          positionMs: 40,
          speaking: true,
        });
        c.send(1, { type: "speech-end", positionMs: 120, durationMs: 100 });
        return {
          format: PRESETS.speech,
          frames: 4,
          bytes: 0,
          durationMs: 40,
          droppedFrames: 0,
          stoppedBySilence: true,
        };
      },
      "plugin:audiocapture.Control": (c) => {
        controls.push(c.args[0]);
      },
    });
    cleanup = go.uninstall;

    const session = await startCapture({ ...PRESETS.speech, highPass: true });
    expect(session.id).toBe("sess-1");
    expect(session.format).toEqual(PRESETS.speech);

    const levels: AudioLevel[] = [];
    const speechStarts: number[] = [];
    const speechEnds: [number, number][] = [];
    session.onLevel((l) => levels.push(l));
    session.onSpeechStart((p) => speechStarts.push(p));
    session.onSpeechEnd((p, d) => speechEnds.push([p, d]));

    await session.pause();
    await session.resume();
    await session.setMuted(true);
    await session.setGain(0.75);

    const chunks = [];
    for await (const chunk of session) {
      chunks.push(chunk);
    }
    const result = await session.closed;

    expect(chunks).toHaveLength(1);
    expect([...chunks[0]!.pcm16]).toEqual([16384, -16384, 0, 32767]);
    expect(chunks[0]!.float32()[0]).toBeCloseTo(0.5, 3);
    expect(levels).toHaveLength(1);
    expect(speechStarts).toEqual([20]);
    expect(speechEnds).toEqual([[120, 100]]);
    expect(result.stoppedBySilence).toBe(true);
    expect(controls).toEqual([
      { id: "sess-1", action: "pause", gain: 0 },
      { id: "sess-1", action: "resume", gain: 0 },
      { id: "sess-1", action: "mute", gain: 0 },
      { id: "sess-1", action: "gain", gain: 0.75 },
    ]);
  });

  it("supports recordToFile without streaming PCM over IPC", async () => {
    const go = fakeGo({
      "plugin:audiocapture.Start": async (c) => {
        const req = c.args[0] as { fileName: string; streamPCM: boolean };
        expect(req.fileName).toBe("note.wav");
        expect(req.streamPCM).toBe(false);
        c.send(1, { type: "ready", id: "sess-2", format: PRESETS.studio });
        c.send(1, {
          type: "level",
          level: { peak: 0.5, rms: 0.3, peakDB: -6, rmsDB: -10.5, clipped: false },
          positionMs: 20,
          speaking: false,
        });
        await new Promise<void>((resolve) => c.signal.addEventListener("abort", () => resolve(), { once: true }));
        return { fileName: "note.wav", format: PRESETS.studio, frames: 960, bytes: 3884, durationMs: 20 };
      },
      "plugin:audiocapture.Control": () => {},
    });
    cleanup = go.uninstall;

    const session = await recordToFile("note.wav", { ...PRESETS.studio });
    const res = await session.stop();
    expect(res.fileName).toBe("note.wav");
    expect(res.bytes).toBe(3884);
  });

  it("throws AudioCaptureError when Go rejects start", async () => {
    const go = fakeGo({
      "plugin:audiocapture.Start": () => ({ code: "permission-denied", message: "mic denied" }),
    });
    cleanup = go.uninstall;

    let caught: unknown;
    try {
      await startCapture();
    } catch (e) {
      caught = e;
    }
    expect(caught).toBeInstanceOf(AudioCaptureError);
    expect((caught as AudioCaptureError).code).toBe("permission-denied");
  });

  it("converts between PCM16 and Float32 cleanly", () => {
    const f = new Float32Array([-1.5, -1, -0.5, 0, 0.5, 1, 1.5, Number.NaN]);
    const p = float32ToPCM16(f);
    expect([...p]).toEqual([-32768, -32768, -16384, 0, 16384, 32767, 32767, 0]);
    const back = pcm16ToFloat32(p);
    expect(back[2]).toBeCloseTo(-0.5, 4);
    expect(back[4]).toBeCloseTo(0.5, 4);
  });
});
