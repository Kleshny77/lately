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
    private static let allowLocalHttp = true
    #else
    static let defaultEndpoint = ""
    private static let allowLocalHttp = false
    #endif

    private static var testNamespace: String? {
        #if DEBUG && targetEnvironment(simulator)
        guard let raw = ProcessInfo.processInfo.environment["LATELY_IOS_DEMO_NAMESPACE"] else { return nil }
        return UUID(uuidString: raw)?.uuidString
        #else
        return nil
        #endif
    }

    static func allowsEndpoint(_ endpoint: String) -> Bool {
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

    static func makeClient() throws -> HistoryClient {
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

        try files.createDirectory(
            at: directory,
            withIntermediateDirectories: true,
            attributes: [.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication]
        )
        var resources = URLResourceValues()
        resources.isExcludedFromBackup = true
        try directory.setResourceValues(resources)

        return PlatformHistory().create(
            databasePath: directory.appendingPathComponent("history.sqlite").path,
            vault: KeychainSessionVault(account: namespace ?? "current"),
            allowLocalHttp: allowLocalHttp
        )
    }
}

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
        #if DEBUG && targetEnvironment(simulator)
        // The shared client's HTTP allowlist also contains Android's emulator address.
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
