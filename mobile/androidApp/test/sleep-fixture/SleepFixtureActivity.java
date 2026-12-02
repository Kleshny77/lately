package test.lately.sleepfixture;

import android.app.Activity;
import android.health.connect.HealthConnectException;
import android.health.connect.HealthConnectManager;
import android.health.connect.datatypes.Metadata;
import android.health.connect.datatypes.SleepSessionRecord;
import android.os.Bundle;
import android.os.OutcomeReceiver;
import android.util.Log;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneId;
import java.util.List;

public final class SleepFixtureActivity extends Activity {
    private static final String LOG = "LatelySleepFixture";
    private static final ZoneId ACCOUNT_ZONE = ZoneId.of("Europe/Moscow");

    @Override
    protected void onCreate(Bundle state) {
        super.onCreate(state);
        String run = getIntent().getStringExtra("run");
        String phase = getIntent().getStringExtra("phase");
        if (run == null || !run.matches("[a-f0-9]{12}")) {
            finish();
            return;
        }
        try {
            LocalDate date = LocalDate.parse(getIntent().getStringExtra("date"));
            if (date.isBefore(LocalDate.now(ACCOUNT_ZONE).minusDays(4)) ||
                    !date.isBefore(LocalDate.now(ACCOUNT_ZONE)) ||
                    !("confirm".equals(phase) || "correct".equals(phase))) {
                report(run, "Invalid date or phase");
                return;
            }
            boolean first = "confirm".equals(phase);
            Instant start = date.atTime(first ? 0 : 1, first ? 45 : 15).atZone(ACCOUNT_ZONE).toInstant();
            Instant end = date.atTime(8, 0).atZone(ACCOUNT_ZONE).toInstant();
            Metadata metadata = new Metadata.Builder()
                    .setRecordingMethod(Metadata.RECORDING_METHOD_MANUAL_ENTRY)
                    .setClientRecordId("synthetic-main-night-" + date)
                    .setClientRecordVersion(first ? 1 : 2)
                    .build();
            SleepSessionRecord sleep = new SleepSessionRecord.Builder(metadata, start, end)
                    .setStartZoneOffset(ACCOUNT_ZONE.getRules().getOffset(start))
                    .setEndZoneOffset(ACCOUNT_ZONE.getRules().getOffset(end))
                    .setStages(List.of(new SleepSessionRecord.Stage(start, end,
                            SleepSessionRecord.StageType.STAGE_TYPE_SLEEPING)))
                    .build();
            HealthConnectManager health = getSystemService(HealthConnectManager.class);
            health.insertRecords(List.of(sleep), getMainExecutor(), new OutcomeReceiver<>() {
                @Override
                public void onResult(android.health.connect.InsertRecordsResponse response) {
                    report(run, "OK");
                }

                @Override
                public void onError(HealthConnectException error) {
                    report(run, error.toString());
                }
            });
        } catch (RuntimeException error) {
            report(run, error.toString());
        }
    }

    private void report(String run, String result) {
        finish();
        Log.i(LOG, run + " " + result);
    }
}
