import Foundation
import HistoryCore
import Security

enum PlatformStorage {
    #if DEBUG && targetEnvironment(simulator)
    static var defaultEndpoint: String {
        if testNamespace != nil,
           let address = ProcessInfo.processInfo.environment["LATELY_IOS_DEMO_URL"],
           allowsEndpoint(address) {
            return address
        }
        return "http://127.0.0.1:8080"
    }
    static var habitTodayOverride: String? {
        guard testNamespace != nil else { return nil }
        return ProcessInfo.processInfo.environment["LATELY_IOS_HABIT_TODAY"]
    }
    static var wellbeingDateOverride: String? {
        guard testNamespace != nil else { return nil }
        return ProcessInfo.processInfo.environment["LATELY_IOS_WELLBEING_DATE"]
    }
    static var weightSyncFixture: String? {
        guard weightSyncFixtureOrigin != nil else { return nil }
        return ProcessInfo.processInfo.environment["LATELY_IOS_WEIGHT_SYNC_FIXTURE"]
    }

    static var weightSyncFixtureOrigin: String? {
        guard testNamespace != nil,
              ProcessInfo.processInfo.environment["LATELY_IOS_WEIGHT_SYNC_FIXTURE"] != nil,
              let override = ProcessInfo.processInfo.environment["LATELY_IOS_DEMO_URL"],
              let url = URLComponents(string: override),
              let host = url.host, let port = url.port,
              ["127.0.0.1", "localhost"].contains(host),
              override == "http://\(host):\(port)" else { return nil }
        return override
    }
    private static let allowLocalHttp = true
    #elseif DEBUG
    static var defaultEndpoint: String { deviceDemo?.origin ?? "" }
    private static let allowLocalHttp = false
    private static let isDeviceDemo = Bundle.main.bundleIdentifier == "personal.lately.ios.demo"
    private static let deviceDemo = isDeviceDemo ? DeviceDemo(environment: ProcessInfo.processInfo.environment) : nil
    #else
    static let defaultEndpoint = ""
    private static let allowLocalHttp = false
    #endif

    private static var testNamespace: String? {
        #if DEBUG && targetEnvironment(simulator)
        guard let raw = ProcessInfo.processInfo.environment["LATELY_IOS_DEMO_NAMESPACE"] else { return nil }
        return UUID(uuidString: raw)?.uuidString
        #elseif DEBUG
        return deviceDemo?.namespace
        #else
        return nil
        #endif
    }

    static func allowsEndpoint(_ endpoint: String) -> Bool {
        #if DEBUG && !targetEnvironment(simulator)
        if isDeviceDemo {
            return deviceDemo?.matchesOrigin(endpoint) == true
        }
        #endif
        guard let url = URLComponents(string: endpoint) else { return false }
        switch url.scheme?.lowercased() {
        case "https":
            return true
        case "http" where allowLocalHttp:
            let host = url.percentEncodedHost?.lowercased()
            return host == "127.0.0.1" || host == "localhost"
        default:
            return false
        }
    }

    @MainActor private static var client: HistoryClient?

    @MainActor
    static func historyClient() -> HistoryClient? {
        if client == nil { client = try? makeClient() }
        return client
    }

    #if DEBUG
    static func weightSyncDirectory() throws -> URL {
        let directory = try dataDirectory().appendingPathComponent("WeightSync", isDirectory: true)
        try preparePrivateDirectory(directory, protection: .complete)
        return directory
    }
    #endif

    private static func dataDirectory() throws -> URL {
        let namespace = testNamespace
        let files = FileManager.default
        var directory = try files.url(
            for: .applicationSupportDirectory,
            in: .userDomainMask,
            appropriateFor: nil,
            create: true
        ).appendingPathComponent("MealHistory", isDirectory: true)
        if let namespace {
            directory = directory.appendingPathComponent(namespace, isDirectory: true)
        }
        try preparePrivateDirectory(directory, protection: .completeUntilFirstUserAuthentication)
        return directory
    }

    private static func preparePrivateDirectory(_ path: URL, protection: FileProtectionType) throws {
        try FileManager.default.createDirectory(
            at: path,
            withIntermediateDirectories: true,
            attributes: [.protectionKey: protection]
        )
        var resources = URLResourceValues()
        resources.isExcludedFromBackup = true
        var directory = path
        try directory.setResourceValues(resources)
    }

    private static func makeClient() throws -> HistoryClient {
        #if DEBUG && !targetEnvironment(simulator)
        guard !isDeviceDemo || deviceDemo != nil else { throw DeviceDemo.ConfigurationError.invalid }
        #endif
        let directory = try dataDirectory()
        let databasePath = directory.appendingPathComponent("history.sqlite").path
        let vault = KeychainSessionVault(account: testNamespace ?? "current")
        #if DEBUG && !targetEnvironment(simulator)
        if let deviceDemo {
            guard let client = PlatformHistory().createDeviceDemo(
                databasePath: databasePath, vault: vault, serverCredential: deviceDemo.credential(for:)
            ) else { throw DeviceDemo.ConfigurationError.invalid }
            return client
        }
        #endif
        return PlatformHistory().create(
            databasePath: databasePath,
            vault: vault,
            allowLocalHttp: allowLocalHttp
        )
    }
}

#if DEBUG && !targetEnvironment(simulator)
private struct DeviceDemo {
    enum ConfigurationError: Error { case invalid }

    let origin: String
    let namespace: String
    private let host: String
    private let port: Int
    private let anchor: SecCertificate

    init?(environment: [String: String]) {
        guard let origin = environment["LATELY_IOS_DEMO_URL"],
              let url = URLComponents(string: origin), let host = url.host, let port = url.port,
              (1...65535).contains(port), origin == "https://\(host):\(port)", Self.isPrivateIPv4(host),
              let rawNamespace = environment["LATELY_IOS_DEMO_NAMESPACE"],
              let namespace = UUID(uuidString: rawNamespace),
              let encodedAnchor = environment["LATELY_IOS_DEVICE_DEMO_CERT"],
              encodedAnchor.utf8.count <= 16_384, let der = Data(base64Encoded: encodedAnchor),
              let anchor = SecCertificateCreateWithData(nil, der as CFData) else { return nil }

        self.origin = origin
        self.namespace = namespace.uuidString
        self.host = host
        self.port = port
        self.anchor = anchor
    }

    func credential(for challenge: URLAuthenticationChallenge) -> URLCredential? {
        let server = challenge.protectionSpace
        var sessionPolicies: CFArray?
        guard server.authenticationMethod == NSURLAuthenticationMethodServerTrust,
              server.host == host, server.port == port, let trust = server.serverTrust,
              // Keep the session's policies and require the exact IP SAN as well.
              SecTrustCopyPolicies(trust, &sessionPolicies) == errSecSuccess,
              let policies = sessionPolicies as? [SecPolicy],
              SecTrustSetPolicies(trust, (policies + [SecPolicyCreateSSL(true, host as CFString)]) as CFArray)
                  == errSecSuccess,
              SecTrustSetAnchorCertificates(trust, [anchor] as CFArray) == errSecSuccess,
              SecTrustSetAnchorCertificatesOnly(trust, true) == errSecSuccess,
              SecTrustSetNetworkFetchAllowed(trust, false) == errSecSuccess,
              SecTrustEvaluateWithError(trust, nil),
              let chain = SecTrustCopyCertificateChain(trust) as? [SecCertificate], chain.count == 2,
              SecCertificateCopyData(chain[1]) as Data == SecCertificateCopyData(anchor) as Data else {
            return nil
        }
        return URLCredential(trust: trust)
    }

    func matchesOrigin(_ endpoint: String) -> Bool {
        endpoint == origin || (port == 443 && endpoint == "https://\(host)")
    }

    private static func isPrivateIPv4(_ host: String) -> Bool {
        let octets = host.split(separator: ".").compactMap { UInt8($0) }
        guard octets.count == 4, octets.map(String.init).joined(separator: ".") == host else { return false }
        return octets[0] == 10 || (octets[0] == 172 && (16...31).contains(octets[1])) ||
            (octets[0] == 192 && octets[1] == 168)
    }
}
#endif

private final class KeychainSessionVault: NSObject, SessionVault {
    private let account: String

    init(account: String) {
        self.account = account
        super.init()
    }

    private var item: [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: "personal.lately.ios.session",
            kSecAttrAccount as String: account,
            kSecAttrSynchronizable as String: false
        ]
    }

    func read() -> String? {
        var query = item
        query[kSecReturnData as String] = true
        query[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: CFTypeRef?
        guard SecItemCopyMatching(query as CFDictionary, &result) == errSecSuccess,
              let data = result as? Data else {
            return nil
        }
        #if DEBUG
        // Validate the restored endpoint against the platform's current transport policy.
        guard let session = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
              let origin = session["origin"] as? String,
              PlatformStorage.allowsEndpoint(origin) else { return nil }
        #endif
        return String(data: data, encoding: .utf8)
    }

    func write(value: String) -> Bool {
        let attributes: [String: Any] = [
            kSecValueData as String: Data(value.utf8),
            kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        ]
        let update = SecItemUpdate(item as CFDictionary, attributes as CFDictionary)
        if update == errSecItemNotFound {
            let newItem = item.merging(attributes) { _, new in new }
            return SecItemAdd(newItem as CFDictionary, nil) == errSecSuccess
        }
        return update == errSecSuccess
    }

    func remove() -> Bool {
        let result = SecItemDelete(item as CFDictionary)
        return result == errSecSuccess || result == errSecItemNotFound
    }
}
