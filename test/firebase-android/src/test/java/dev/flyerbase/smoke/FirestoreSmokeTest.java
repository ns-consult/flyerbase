package dev.flyerbase.smoke;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;

import android.content.Context;
import androidx.test.core.app.ApplicationProvider;
import com.google.android.gms.tasks.Task;
import com.google.android.gms.tasks.Tasks;
import com.google.firebase.FirebaseApp;
import com.google.firebase.FirebaseOptions;
import com.google.firebase.Timestamp;
import com.google.firebase.firestore.AggregateSource;
import com.google.firebase.firestore.CollectionReference;
import com.google.firebase.firestore.DocumentReference;
import com.google.firebase.firestore.DocumentSnapshot;
import com.google.firebase.firestore.FieldValue;
import com.google.firebase.firestore.FirebaseFirestore;
import com.google.firebase.firestore.ListenerRegistration;
import com.google.firebase.firestore.MetadataChanges;
import com.google.firebase.firestore.Query;
import com.google.firebase.firestore.QuerySnapshot;
import com.google.firebase.firestore.Source;
import com.google.firebase.firestore.WriteBatch;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.LinkedBlockingQueue;
import java.util.concurrent.TimeUnit;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;
import org.robolectric.annotation.LooperMode;

/**
 * The Firebase Android SDK, unchanged, against flyerbase-firestore: gRPC over
 * OkHttp, with the SDK's own cache and listeners. Robolectric runs it on the
 * JVM, so it needs no phone emulator.
 */
@RunWith(RobolectricTestRunner.class)
@Config(sdk = 35)
@LooperMode(LooperMode.Mode.INSTRUMENTATION_TEST) // a main thread of its own, as on a phone
public class FirestoreSmokeTest {
  private static final long TIMEOUT = 20;
  private final String run = UUID.randomUUID().toString();
  private FirebaseApp app;
  private FirebaseFirestore db;

  @Before
  public void connect() {
    Context context = ApplicationProvider.getApplicationContext();
    app =
        FirebaseApp.initializeApp(
            context,
            new FirebaseOptions.Builder().setProjectId("demo").setApplicationId("1:1:android:1").setApiKey("x").build(),
            run);
    db = FirebaseFirestore.getInstance(app);
    String[] at = System.getenv().getOrDefault("FIRESTORE_EMULATOR_HOST", "127.0.0.1:8091").split(":");
    db.useEmulator(at[0], Integer.parseInt(at[1]));
  }

  @After
  public void close() throws Exception {
    await(db.terminate());
    app.delete();
  }

  private static <T> T await(Task<T> task) throws Exception {
    return Tasks.await(task, TIMEOUT, TimeUnit.SECONDS);
  }

  private static List<String> ids(QuerySnapshot s) {
    List<String> out = new ArrayList<>();
    for (DocumentSnapshot d : s.getDocuments()) {
      out.add(d.getId());
    }
    return out;
  }

  @Test
  public void writesAndReads() throws Exception {
    DocumentReference ref = db.document("notes/" + run);
    Timestamp at = new Timestamp(1700000000, 123456000);
    await(ref.set(Map.of("title", "hi", "at", at, "n", 1, "nan", Double.NaN, "tags", List.of("a"), "empty", Map.of())));
    await(ref.update("n", FieldValue.increment(2), "seen", FieldValue.serverTimestamp(), "tags", FieldValue.arrayUnion("b")));
    DocumentSnapshot s = await(ref.get(Source.SERVER));
    assertEquals(3L, s.get("n"));
    assertEquals(at, s.getTimestamp("at"));
    assertEquals(Double.NaN, s.get("nan"));
    assertEquals(List.of("a", "b"), s.get("tags"));
    assertEquals(Map.of(), s.get("empty"));
    assertNotNull(s.getTimestamp("seen"));
    await(ref.delete());
    assertFalse(await(ref.get(Source.SERVER)).exists());
  }

  @Test
  public void queriesAndCount() throws Exception {
    CollectionReference c = db.collection("cities/" + run + "/cities");
    WriteBatch b = db.batch();
    Map<String, Integer> pops = Map.of("a", 3, "b", 1, "c", 2, "d", 5);
    pops.forEach((id, pop) -> b.set(c.document(id), Map.of("pop", pop, "big", pop > 2)));
    await(b.commit());
    Query q = c.whereGreaterThanOrEqualTo("pop", 2).orderBy("pop");
    QuerySnapshot first = await(q.limit(2).get(Source.SERVER));
    assertEquals(List.of("c", "a"), ids(first));
    assertEquals(List.of("d"), ids(await(q.startAfter(first.getDocuments().get(1)).get(Source.SERVER))));
    assertEquals(2, await(c.whereEqualTo("big", true).count().get(AggregateSource.SERVER)).getCount());
  }

  @Test
  public void transactionsKeepEveryIncrement() throws Exception {
    DocumentReference ref = db.document("counters/" + run);
    await(ref.set(Map.of("n", 0)));
    List<Task<Void>> all = new ArrayList<>();
    for (int i = 0; i < 5; i++) {
      all.add(
          db.runTransaction(
              tx -> {
                tx.update(ref, "n", tx.get(ref).getLong("n") + 1);
                return null;
              }));
    }
    await(Tasks.whenAll(all));
    assertEquals(5L, await(ref.get(Source.SERVER)).get("n"));
  }

  @Test
  public void listenerSeesLocalWritesThenTheServers() throws Exception {
    CollectionReference c = db.collection("rooms/" + run + "/messages");
    LinkedBlockingQueue<Object> events = new LinkedBlockingQueue<>();
    ListenerRegistration reg =
        c.orderBy("n").addSnapshotListener(MetadataChanges.INCLUDE, (s, e) -> events.add(e != null ? e : s));
    try {
      assertEquals(List.of(), ids(until(events, List.of(), false)));
      Task<Void> m2 = c.document("m2").set(Map.of("n", 2));
      until(events, List.of("m2"), true);
      await(m2);
      until(events, List.of("m2"), false);
      await(c.document("m1").set(Map.of("n", 1)));
      until(events, List.of("m1", "m2"), false);
      await(c.document("m2").delete());
      until(events, List.of("m1"), false);
    } finally {
      reg.remove();
    }
  }

  /** Waits for a snapshot of exactly these documents, pending or confirmed by the server. */
  private static QuerySnapshot until(LinkedBlockingQueue<Object> events, List<String> want, boolean pending) throws Exception {
    List<String> seen = new ArrayList<>();
    long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(TIMEOUT);
    while (true) {
      Object e = events.poll(deadline - System.nanoTime(), TimeUnit.NANOSECONDS);
      assertTrue("wanted " + want + " pending=" + pending + ", saw " + seen, e != null);
      if (e instanceof Exception) {
        throw (Exception) e;
      }
      QuerySnapshot s = (QuerySnapshot) e;
      boolean isPending = s.getMetadata().hasPendingWrites();
      seen.add(ids(s) + " pending=" + isPending + " cache=" + s.getMetadata().isFromCache());
      if (ids(s).equals(want) && isPending == pending && (pending || !s.getMetadata().isFromCache())) {
        return s;
      }
    }
  }
}
