import AVFoundation
import Foundation

final class AudioCapturePlugin: MyGoPlugin {
    private let queue = DispatchQueue(label: "dev.mygo.audiocapture")
    private var engine: AVAudioEngine?
    private var activeID: String?

    func call(_ method: String, _ args: [String: Any], _ reply: @escaping PluginReply) {
        queue.async {
            switch method {
            case "devices":
                self.listDevices(reply)
            case "start":
                self.start(args, reply)
            case "stop":
                self.stop(args["id"] as? String)
                reply(.success(nil))
            default:
                reply(.failure(PluginFailure("NoMethod", method)))
            }
        }
    }

    private func listDevices(_ reply: @escaping PluginReply) {
        let session = AVAudioSession.sharedInstance()
        try? session.setCategory(.playAndRecord, mode: .measurement, options: [.defaultToSpeaker, .allowBluetooth])
        let inputs = session.availableInputs ?? []
        let currentUID = session.currentRoute.inputs.first?.uid
        let list: [[String: Any]] = inputs.map { port in
            [
                "id": port.uid,
                "name": port.portName,
                "kind": "microphone",
                "channels": max(1, port.channels?.count ?? 1),
                "sampleRate": Int(session.sampleRate),
                "isDefault": port.uid == currentUID || inputs.count == 1,
            ]
        }
        reply(.success(["devices": list]))
    }

    private func start(_ args: [String: Any], _ reply: @escaping PluginReply) {
        stop(nil)
        let session = AVAudioSession.sharedInstance()
        let perm = session.recordPermission
        if perm == .denied {
            reply(.failure(PluginFailure("PermissionDenied", "microphone permission denied")))
            return
        }
        if perm == .undetermined {
            session.requestRecordPermission { granted in
                self.queue.async {
                    if granted {
                        self.startEngine(args, reply)
                    } else {
                        reply(.failure(PluginFailure("PermissionDenied", "microphone permission denied")))
                    }
                }
            }
            return
        }
        startEngine(args, reply)
    }

    private func startEngine(_ args: [String: Any], _ reply: @escaping PluginReply) {
        let session = AVAudioSession.sharedInstance()
        do {
            try session.setCategory(.playAndRecord, mode: .measurement, options: [.defaultToSpeaker, .allowBluetooth])
            if let devID = args["deviceId"] as? String, !devID.isEmpty,
               let port = session.availableInputs?.first(where: { $0.uid == devID }) {
                try session.setPreferredInput(port)
            }
            try session.setActive(true)
        } catch {
            reply(.failure(PluginFailure("AudioSession", error.localizedDescription)))
            return
        }

        let engine = AVAudioEngine()
        let input = engine.inputNode
        let hwFormat = input.outputFormat(forBus: 0)
        if hwFormat.sampleRate <= 0 || hwFormat.channelCount == 0 {
            reply(.failure(PluginFailure("NoDevice", "no audio input available")))
            return
        }

        let reqRate = Double(args["sampleRate"] as? Int ?? Int(hwFormat.sampleRate))
        let reqChannels = AVAudioChannelCount(max(1, min(2, args["channels"] as? Int ?? 1)))
        let frameMs = max(10, min(200, args["frameMs"] as? Int ?? 20))
        let tapFrames = AVAudioFrameCount(max(256, Int(hwFormat.sampleRate * Double(frameMs) / 1000.0)))

        guard let targetFmt = AVAudioFormat(
            commonFormat: .pcmFormatInt16,
            sampleRate: reqRate > 0 ? reqRate : hwFormat.sampleRate,
            channels: reqChannels,
            interleaved: true
        ) else {
            reply(.failure(PluginFailure("Format", "unsupported audio format")))
            return
        }

        let converter = AVAudioConverter(from: hwFormat, to: targetFmt)
        let id = UUID().uuidString
        self.engine = engine
        self.activeID = id

        input.installTap(onBus: 0, bufferSize: tapFrames, format: hwFormat) { [weak self] buffer, _ in
            guard let self, self.activeID == id, let converter else { return }
            let ratio = targetFmt.sampleRate / hwFormat.sampleRate
            let outCap = AVAudioFrameCount(Double(buffer.frameLength) * ratio) + 64
            guard let outBuf = AVAudioPCMBuffer(pcmFormat: targetFmt, frameCapacity: outCap) else { return }

            var consumed = false
            var convErr: NSError?
            let status = converter.convert(to: outBuf, error: &convErr) { _, outStatus in
                if consumed {
                    outStatus.pointee = .noDataNow
                    return nil
                }
                consumed = true
                outStatus.pointee = .haveData
                return buffer
            }
            if status == .error || outBuf.frameLength == 0 { return }
            guard let ptr = outBuf.int16ChannelData?[0] else { return }
            let byteCount = Int(outBuf.frameLength) * Int(reqChannels) * MemoryLayout<Int16>.size
            let data = Data(bytes: ptr, count: byteCount)
            PluginHost.emit("audiocapture", "samples", [
                "id": id,
                "pcm16": data.base64EncodedString(),
            ])
        }

        do {
            try engine.start()
            reply(.success([
                "id": id,
                "sampleRate": Int(targetFmt.sampleRate),
                "channels": Int(reqChannels),
            ]))
        } catch {
            stop(id)
            reply(.failure(PluginFailure("StartFailed", error.localizedDescription)))
        }
    }

    private func stop(_ id: String?) {
        if let id, let activeID, id != activeID { return }
        activeID = nil
        if let engine {
            engine.inputNode.removeTap(onBus: 0)
            engine.stop()
            self.engine = nil
        }
    }
}
