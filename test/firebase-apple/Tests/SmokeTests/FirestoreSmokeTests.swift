import FirebaseCore
import FirebaseFirestore
import XCTest

/// The Firebase Apple SDK, unchanged, against flyerbase-firestore over gRPC.
/// It runs on macOS, with the SDK's code for iOS, so it needs no simulator.
final class FirestoreSmokeTests: XCTestCase {
  private var app: FirebaseApp!
  private var db: Firestore!
  private let run = UUID().uuidString

  override func setUp() async throws {
    let options = FirebaseOptions(googleAppID: "1:123:ios:123ab", gcmSenderID: "123")
    options.projectID = "demo"
    options.apiKey = "x"
    let name = "smoke_" + run.replacingOccurrences(of: "-", with: "_")
    FirebaseApp.configure(name: name, options: options)
    app = try XCTUnwrap(FirebaseApp.app(name: name))
    db = Firestore.firestore(app: app)
    let host = ProcessInfo.processInfo.environment["FIRESTORE_EMULATOR_HOST"] ?? "127.0.0.1:8091"
    // Not useEmulator: with these settings after it, the SDK still tried TLS.
    // The emulator speaks plaintext, so it retried the handshake forever.
    let settings = db.settings
    settings.host = host
    settings.isSSLEnabled = false
    settings.cacheSettings = MemoryCacheSettings()
    settings.dispatchQueue = DispatchQueue(label: "smoke")
    db.settings = settings
  }

  override func tearDown() async throws {
    try await db.terminate()
    _ = await app.delete()
  }

  private func ids(_ s: QuerySnapshot) -> [String] { s.documents.map(\.documentID) }

  func testWritesAndReads() async throws {
    let ref = db.document("notes/\(run)")
    let at = Timestamp(seconds: 1_700_000_000, nanoseconds: 123_456_000)
    try await ref.setData([
      "title": "hi", "at": at, "n": 1, "nan": Double.nan, "tags": ["a"], "empty": [String: Any](),
    ])
    try await ref.updateData([
      "n": FieldValue.increment(Int64(2)), "seen": FieldValue.serverTimestamp(),
      "tags": FieldValue.arrayUnion(["b"]),
    ])
    let s = try await ref.getDocument(source: .server)
    XCTAssertEqual(s.get("n") as? Int, 3)
    XCTAssertEqual(s.get("at") as? Timestamp, at)
    XCTAssertEqual((s.get("nan") as? Double)?.isNaN, true)
    XCTAssertEqual(s.get("tags") as? [String], ["a", "b"])
    XCTAssertEqual((s.get("empty") as? [String: Any])?.count, 0)
    XCTAssertNotNil(s.get("seen") as? Timestamp)
    try await ref.delete()
    let gone = try await ref.getDocument(source: .server)
    XCTAssertFalse(gone.exists)
  }

  func testQueriesAndCount() async throws {
    let c = db.collection("cities/\(run)/cities")
    let b = db.batch()
    for (id, pop) in ["a": 3, "b": 1, "c": 2, "d": 5] {
      b.setData(["pop": pop, "big": pop > 2], forDocument: c.document(id))
    }
    try await b.commit()
    let q = c.whereField("pop", isGreaterThanOrEqualTo: 2).order(by: "pop")
    let first = try await q.limit(to: 2).getDocuments(source: .server)
    XCTAssertEqual(ids(first), ["c", "a"])
    let rest = try await q.start(afterDocument: first.documents[1]).getDocuments(source: .server)
    XCTAssertEqual(ids(rest), ["d"])
    let count = try await c.whereField("big", isEqualTo: true).count.getAggregation(source: .server)
    XCTAssertEqual(count.count.intValue, 2)
  }

  func testTransactionsKeepEveryIncrement() async throws {
    let ref = db.document("counters/\(run)")
    try await ref.setData(["n": 0])
    let db = self.db!
    try await withThrowingTaskGroup(of: Void.self) { group in
      for _ in 0..<5 {
        group.addTask {
          _ = try await db.runTransaction { tx, error in
            do {
              let n = try tx.getDocument(ref).get("n") as? Int ?? 0
              tx.updateData(["n": n + 1], forDocument: ref)
            } catch let e as NSError {
              error?.pointee = e
            }
            return nil
          }
        }
      }
      try await group.waitForAll()
    }
    let s = try await ref.getDocument(source: .server)
    XCTAssertEqual(s.get("n") as? Int, 5)
  }

  func testListenerSeesLocalWritesThenTheServers() async throws {
    let c = db.collection("rooms/\(run)/messages")
    let events = Events()
    let reg = c.order(by: "n").addSnapshotListener(includeMetadataChanges: true) { s, e in
      if let s {
        events.add(
          ids: s.documents.map(\.documentID), pending: s.metadata.hasPendingWrites,
          cache: s.metadata.isFromCache)
      } else {
        events.fail("\(String(describing: e))")
      }
    }
    defer { reg.remove() }
    try await events.wait(for: [], pending: false)
    c.document("m2").setData(["n": 2], completion: nil)
    try await events.wait(for: ["m2"], pending: true)
    try await events.wait(for: ["m2"], pending: false)
    try await c.document("m1").setData(["n": 1])
    try await events.wait(for: ["m1", "m2"], pending: false)
    try await c.document("m2").delete()
    try await events.wait(for: ["m1"], pending: false)
  }
}

/// A listener's snapshots, in order. wait takes them until one matches.
private final class Events: @unchecked Sendable {
  private struct Event {
    let ids: [String]
    let pending: Bool
    let cache: Bool
  }
  struct Failure: Error, CustomStringConvertible { let description: String }

  private let lock = NSLock()
  private var queue: [Event] = []
  private var error: String?

  func add(ids: [String], pending: Bool, cache: Bool) {
    lock.withLock { queue.append(Event(ids: ids, pending: pending, cache: cache)) }
  }

  func fail(_ e: String) { lock.withLock { error = e } }

  /// Waits for a snapshot of exactly these documents, pending or confirmed by the server.
  func wait(for ids: [String], pending: Bool) async throws {
    var seen: [Event] = []
    let deadline = Date().addingTimeInterval(20)
    while Date() < deadline {
      let (next, error) = lock.withLock { (queue.isEmpty ? nil : queue.removeFirst(), self.error) }
      if let error { throw Failure(description: error) }
      guard let next else {
        try await Task.sleep(nanoseconds: 20_000_000)
        continue
      }
      seen.append(next)
      if next.ids == ids && next.pending == pending && (pending || !next.cache) { return }
    }
    throw Failure(description: "wanted \(ids) pending=\(pending), saw \(seen)")
  }
}
