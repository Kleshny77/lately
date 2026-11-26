import Darwin
import Foundation
import ImageIO
import Vision

struct TextFragment {
    let text: String
    let bounds: CGRect
}

func readingOrder(_ fragments: [TextFragment]) -> [String] {
    let topToBottom = fragments.sorted {
        if $0.bounds.midY == $1.bounds.midY {
            return $0.bounds.minX < $1.bounds.minX
        }
        return $0.bounds.midY > $1.bounds.midY
    }
    var rows: [[TextFragment]] = []
    for fragment in topToBottom {
        if let reference = rows.last?.first {
            // Anchor each row to its first box so nearby rows do not merge through intermediate boxes.
            let tolerance = min(reference.bounds.height, fragment.bounds.height) * 0.4
            if abs(reference.bounds.midY - fragment.bounds.midY) <= tolerance {
                rows[rows.count - 1].append(fragment)
                continue
            }
        }
        rows.append([fragment])
    }
    return rows.map { row in
        row.sorted { $0.bounds.minX < $1.bounds.minX }
            .map(\.text)
            .joined(separator: " ")
    }
}

func fail(_ message: String, exitCode: Int32 = 1) -> Never {
    FileHandle.standardError.write(Data((message + "\n").utf8))
    exit(exitCode)
}

let usage = "Usage: swift scripts/recognize_package_label.swift <local-image-file>"
let arguments = Array(CommandLine.arguments.dropFirst())
if arguments == ["--help"] || arguments == ["-h"] {
    print(usage)
    exit(0)
}
guard arguments.count == 1 else {
    fail(usage, exitCode: 64)
}
guard #available(macOS 12.0, *) else {
    fail("Package label recognition requires macOS 12 or later.")
}

let url = URL(fileURLWithPath: arguments[0])
guard let source = CGImageSourceCreateWithURL(url as CFURL, nil),
      let image = CGImageSourceCreateImageAtIndex(source, 0, nil) else {
    fail("Could not read the local file as an image.")
}
let properties = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [String: Any]
let orientationValue = properties?[kCGImagePropertyOrientation as String] as? NSNumber
// ImageIO decodes pixels without applying EXIF orientation. Vision receives it separately.
let orientation = orientationValue.flatMap {
    CGImagePropertyOrientation(rawValue: $0.uint32Value)
} ?? .up

let request = VNRecognizeTextRequest()
request.revision = VNRecognizeTextRequest.currentRevision
request.recognitionLevel = .accurate
request.usesLanguageCorrection = false

do {
    let languages = ["ru-RU", "en-US"]
    let supported = try request.supportedRecognitionLanguages()
    let unavailable = languages.filter { !supported.contains($0) }
    guard unavailable.isEmpty else {
        fail("Vision does not support these recognition languages: " + unavailable.joined(separator: ", "))
    }
    request.recognitionLanguages = languages

    let handler = VNImageRequestHandler(cgImage: image, orientation: orientation, options: [:])
    try handler.perform([request])
    let fragments = (request.results ?? []).compactMap { observation -> TextFragment? in
        guard let text = observation.topCandidates(1).first?.string, !text.isEmpty else {
            return nil
        }
        return TextFragment(text: text, bounds: observation.boundingBox)
    }
    let rows = readingOrder(fragments)
    if !rows.isEmpty {
        FileHandle.standardOutput.write(Data((rows.joined(separator: "\n") + "\n").utf8))
    }
} catch {
    fail("Package label recognition failed: \(error.localizedDescription)")
}
