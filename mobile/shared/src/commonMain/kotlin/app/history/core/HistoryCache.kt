package app.history.core

import androidx.sqlite.SQLiteConnection
import androidx.sqlite.SQLiteStatement
import androidx.sqlite.driver.bundled.BundledSQLiteDriver

internal data class CachedHistory(
    val meals: List<MealEntry>,
    val pendingPortionCorrections: List<PortionCorrectionCommand>,
)

internal data class QueuedPortionCorrection(
    val rowId: Long,
    val command: PortionCorrectionCommand,
    val transcriptJSON: String?,
) {
    val transcript: String? get() = transcriptJSON?.let { historyJson.decodeFromString<String>(it) }
}

internal class HistoryCache(private val databasePath: String) {
    private val driver = BundledSQLiteDriver()

    fun cursor(scope: CacheScope): String? = database { it.readCursor(scope) }

    fun history(scope: CacheScope): CachedHistory = database { db ->
        CachedHistory(db.readMeals(scope), db.readPendingPortionCorrections(scope))
    }

    fun saveVoiceMealDraft(scope: CacheScope, command: VoiceMealCommand): Boolean = database { db ->
        db.writeTransaction {
            val existing = db.readVoiceMealDraft(scope, command.idempotencyKey)
            if (existing != null) return@writeTransaction existing == command

            db.prepare(
                """
                INSERT INTO voice_meal_draft (origin, account_id, operation_key, payload)
                VALUES (?, ?, ?, ?)
                """.trimIndent(),
            ).use { statement ->
                statement.bindScope(scope)
                statement.bindText(3, command.idempotencyKey)
                // JSON keeps a leading BOM inside its string and escapes NUL before binding.
                statement.bindText(4, historyJson.encodeToString(command))
                statement.step()
            }
            true
        }
    }

    fun voiceMealDrafts(scope: CacheScope): List<VoiceMealCommand> = database { db ->
        db.prepare(
            """
            SELECT payload FROM voice_meal_draft
            WHERE origin = ? AND account_id = ? ORDER BY id
            """.trimIndent(),
        ).use { statement ->
            statement.bindScope(scope)
            buildList {
                while (statement.step()) add(statement.readVoiceMealDraft())
            }
        }
    }

    fun nextVoiceMealDraft(scope: CacheScope): VoiceMealCommand? = database { db ->
        db.prepare(
            """
            SELECT payload FROM voice_meal_draft
            WHERE origin = ? AND account_id = ? ORDER BY id LIMIT 1
            """.trimIndent(),
        ).use { statement ->
            statement.bindScope(scope)
            if (statement.step()) statement.readVoiceMealDraft() else null
        }
    }

    fun discardVoiceMealDraft(scope: CacheScope, command: VoiceMealCommand): Boolean = database { db ->
        db.writeTransaction {
            if (db.readVoiceMealDraft(scope, command.idempotencyKey) != command) return@writeTransaction false

            db.prepare(
                "DELETE FROM voice_meal_draft WHERE origin = ? AND account_id = ? AND operation_key = ?",
            ).use { statement ->
                statement.bindScope(scope)
                statement.bindText(3, command.idempotencyKey)
                statement.step()
            }
            check(db.changedOneRow()) { "Voice meal draft was not deleted" }
            true
        }
    }

    fun enqueuePortionCorrection(
        scope: CacheScope,
        command: PortionCorrectionCommand,
        transcript: String? = null,
    ): Boolean = database { db ->
        db.writeTransaction {
            val existing = db.prepare(
                """
                SELECT operation_key, meal_id, grams, expected_revision, id, voice_transcript_json
                FROM pending_portion_correction
                WHERE origin = ? AND account_id = ? AND operation_key = ?
                """.trimIndent(),
            ).use { statement ->
                statement.bindScope(scope)
                statement.bindText(3, command.idempotencyKey)
                if (statement.step()) statement.readQueuedPortionCorrection() else null
            }
            if (existing != null) {
                return@writeTransaction existing.command == command && existing.transcript == transcript
            }

            db.prepare(
                """
                INSERT INTO pending_portion_correction (
                    origin, account_id, operation_key, meal_id, grams, expected_revision, voice_transcript_json
                )
                VALUES (?, ?, ?, ?, ?, ?, ?)
                """.trimIndent(),
            ).use { statement ->
                statement.bindScope(scope)
                statement.bindText(3, command.idempotencyKey)
                statement.bindText(4, command.mealId)
                statement.bindLong(5, command.grams.toLong())
                statement.bindLong(6, command.expectedRevision)
                // A JSON string preserves leading BOM and escapes NUL for SQLite's native bindings.
                statement.bindOptionalText(7, transcript?.let { historyJson.encodeToString(it) })
                statement.step()
            }
            true
        }
    }

    fun nextPortionCorrection(scope: CacheScope): QueuedPortionCorrection? = database { db ->
        db.prepare(
            """
            SELECT operation_key, meal_id, grams, expected_revision, id, voice_transcript_json
            FROM pending_portion_correction
            WHERE origin = ? AND account_id = ? ORDER BY id LIMIT 1
            """.trimIndent(),
        ).use { statement ->
            statement.bindScope(scope)
            if (statement.step()) statement.readQueuedPortionCorrection() else null
        }
    }

    fun removePortionCorrection(scope: CacheScope, queued: QueuedPortionCorrection): Boolean = database { db ->
        db.prepare(
            "DELETE FROM pending_portion_correction WHERE $pendingPortionCorrectionCondition",
        ).use { statement ->
            statement.bindQueuedPortionCorrection(scope, queued, startIndex = 1)
            statement.step()
        }
        db.changedOneRow()
    }

    fun replacePortionCorrection(
        scope: CacheScope,
        queued: QueuedPortionCorrection,
        replacement: PortionCorrectionCommand,
    ): Boolean = database { db ->
        db.prepare(
            """
            UPDATE pending_portion_correction SET operation_key = ?, expected_revision = ?
            WHERE $pendingPortionCorrectionCondition
            """.trimIndent(),
        ).use { statement ->
            statement.bindText(1, replacement.idempotencyKey)
            statement.bindLong(2, replacement.expectedRevision)
            statement.bindQueuedPortionCorrection(scope, queued, startIndex = 3)
            statement.step()
        }
        db.changedOneRow()
    }

    fun replace(scope: CacheScope, expectedCursor: String?, snapshot: Snapshot) = database { db ->
        db.writeTransaction {
            check(db.readCursor(scope) == expectedCursor) { "Cache changed during snapshot fetch" }
            db.deleteMeals(scope)
            db.prepare(upsertMeal).use { statement ->
                for (meal in snapshot.meals) statement.saveMeal(scope, meal)
            }
            db.writeCursor(scope, snapshot.cursor)
        }
    }

    fun apply(scope: CacheScope, expectedCursor: String, page: ChangePage) = database { db ->
        db.writeTransaction {
            check(db.readCursor(scope) == expectedCursor) { "Cache changed during page fetch" }
            db.prepare(upsertMeal).use { upsert ->
                db.prepare("DELETE FROM synced_meal WHERE origin = ? AND account_id = ? AND meal_id = ?")
                    .use { delete ->
                        for (change in page.changes) {
                            when (change.kind) {
                                "upsert" -> upsert.saveMeal(scope, checkNotNull(change.meal))
                                "delete" -> {
                                    delete.bindScope(scope)
                                    delete.bindText(3, change.mealID)
                                    delete.step()
                                    delete.reset()
                                }
                                else -> error("Unexpected history change kind")
                            }
                        }
                    }
            }
            db.writeCursor(scope, page.cursor)
        }
    }

    fun clearSyncedHistory(scope: CacheScope): Unit = database { db ->
        db.writeTransaction {
            db.deleteMeals(scope)
            db.prepare("DELETE FROM history_cursor WHERE origin = ? AND account_id = ?").use {
                it.bindScope(scope)
                it.step()
            }
        }
    }

    private fun <T> database(block: (SQLiteConnection) -> T): T = driver.open(databasePath).use { db ->
        db.execute("PRAGMA busy_timeout = 3000")
        db.execute(
            """
            CREATE TABLE IF NOT EXISTS synced_meal (
                origin TEXT NOT NULL,
                account_id TEXT NOT NULL,
                meal_id TEXT NOT NULL,
                event_date TEXT NOT NULL,
                recorded_at TEXT NOT NULL,
                payload TEXT NOT NULL,
                PRIMARY KEY (origin, account_id, meal_id)
            )
            """.trimIndent(),
        )
        db.execute(
            """
            CREATE TABLE IF NOT EXISTS history_cursor (
                origin TEXT NOT NULL,
                account_id TEXT NOT NULL,
                cursor TEXT NOT NULL,
                PRIMARY KEY (origin, account_id)
            )
            """.trimIndent(),
        )
        db.execute(
            """
            CREATE TABLE IF NOT EXISTS pending_portion_correction (
                id INTEGER PRIMARY KEY,
                origin TEXT NOT NULL,
                account_id TEXT NOT NULL,
                operation_key TEXT NOT NULL,
                meal_id TEXT NOT NULL,
                grams INTEGER NOT NULL,
                expected_revision INTEGER NOT NULL,
                voice_transcript_json TEXT,
                UNIQUE (origin, account_id, operation_key)
            )
            """.trimIndent(),
        )
        db.ensurePendingPortionTranscriptColumn()
        db.execute(
            """
            CREATE TABLE IF NOT EXISTS voice_meal_draft (
                id INTEGER PRIMARY KEY,
                origin TEXT NOT NULL,
                account_id TEXT NOT NULL,
                operation_key TEXT NOT NULL,
                payload TEXT NOT NULL,
                UNIQUE (origin, account_id, operation_key)
            )
            """.trimIndent(),
        )
        block(db)
    }
}

private val upsertMeal = """
    INSERT INTO synced_meal (origin, account_id, meal_id, event_date, recorded_at, payload)
    VALUES (?, ?, ?, ?, ?, ?)
    ON CONFLICT (origin, account_id, meal_id) DO UPDATE SET
        event_date = excluded.event_date, recorded_at = excluded.recorded_at, payload = excluded.payload
""".trimIndent()

private val pendingPortionCorrectionCondition = """
    origin = ? AND account_id = ? AND id = ? AND operation_key = ?
        AND meal_id = ? AND grams = ? AND expected_revision = ? AND voice_transcript_json IS ?
""".trimIndent()

private fun SQLiteStatement.bindQueuedPortionCorrection(
    scope: CacheScope,
    queued: QueuedPortionCorrection,
    startIndex: Int,
) {
    val command = queued.command
    bindText(startIndex, scope.origin)
    bindText(startIndex + 1, scope.accountID)
    bindLong(startIndex + 2, queued.rowId)
    bindText(startIndex + 3, command.idempotencyKey)
    bindText(startIndex + 4, command.mealId)
    bindLong(startIndex + 5, command.grams.toLong())
    bindLong(startIndex + 6, command.expectedRevision)
    bindOptionalText(startIndex + 7, queued.transcriptJSON)
}

private fun SQLiteStatement.bindOptionalText(index: Int, value: String?) {
    if (value == null) bindNull(index) else bindText(index, value)
}

private fun SQLiteConnection.ensurePendingPortionTranscriptColumn() {
    if (hasPendingPortionTranscriptColumn()) return
    writeTransaction<Unit> {
        // Another connection may have upgraded the database while this one waited to write.
        if (!hasPendingPortionTranscriptColumn()) {
            execute("ALTER TABLE pending_portion_correction ADD COLUMN voice_transcript_json TEXT")
        }
    }
}

private fun SQLiteConnection.hasPendingPortionTranscriptColumn(): Boolean =
    prepare("PRAGMA table_info(pending_portion_correction)").use { statement ->
        while (statement.step()) {
            if (statement.getText(1) == "voice_transcript_json") return@use true
        }
        false
    }

private fun SQLiteConnection.changedOneRow(): Boolean = prepare("SELECT changes()").use { statement ->
    check(statement.step())
    statement.getLong(0) == 1L
}

private fun SQLiteStatement.bindScope(scope: CacheScope) {
    bindText(1, scope.origin)
    bindText(2, scope.accountID)
}

private fun SQLiteConnection.readMeals(scope: CacheScope): List<MealEntry> = prepare(
    """
    SELECT payload FROM synced_meal WHERE origin = ? AND account_id = ?
    ORDER BY event_date DESC, rtrim(recorded_at, 'Z') DESC, meal_id
    """.trimIndent(),
).use { statement ->
    statement.bindScope(scope)
    buildList {
        while (statement.step()) {
            add(historyJson.decodeFromString<MealEntry>(statement.getText(0)))
        }
    }
}

private fun SQLiteConnection.readPendingPortionCorrections(scope: CacheScope): List<PortionCorrectionCommand> = prepare(
    """
    SELECT operation_key, meal_id, grams, expected_revision FROM pending_portion_correction
    WHERE origin = ? AND account_id = ? ORDER BY id
    """.trimIndent(),
).use { statement ->
    statement.bindScope(scope)
    buildList {
        while (statement.step()) add(statement.readPortionCorrection())
    }
}

private fun SQLiteConnection.readVoiceMealDraft(scope: CacheScope, operationKey: String): VoiceMealCommand? =
    prepare(
        "SELECT payload FROM voice_meal_draft WHERE origin = ? AND account_id = ? AND operation_key = ?",
    ).use { statement ->
        statement.bindScope(scope)
        statement.bindText(3, operationKey)
        if (statement.step()) statement.readVoiceMealDraft() else null
    }

private fun SQLiteStatement.readVoiceMealDraft(): VoiceMealCommand =
    historyJson.decodeFromString(getText(0))

private fun SQLiteStatement.readQueuedPortionCorrection(): QueuedPortionCorrection = QueuedPortionCorrection(
    rowId = getLong(4),
    command = readPortionCorrection(),
    transcriptJSON = if (isNull(5)) null else getText(5),
)

private fun SQLiteStatement.readPortionCorrection(): PortionCorrectionCommand = PortionCorrectionCommand(
    mealId = getText(1),
    grams = getLong(2).toInt(),
    expectedRevision = getLong(3),
    idempotencyKey = getText(0),
)

private fun SQLiteStatement.saveMeal(scope: CacheScope, meal: MealEntry) {
    bindScope(scope)
    bindText(3, meal.id)
    bindText(4, meal.date)
    bindText(5, meal.recordedAt)
    bindText(6, historyJson.encodeToString(meal))
    step()
    reset()
}

private fun SQLiteConnection.readCursor(scope: CacheScope): String? =
    prepare("SELECT cursor FROM history_cursor WHERE origin = ? AND account_id = ?").use {
        it.bindScope(scope)
        if (it.step()) it.getText(0) else null
    }

private fun SQLiteConnection.writeCursor(scope: CacheScope, cursor: String) {
    prepare(
        """
        INSERT INTO history_cursor (origin, account_id, cursor) VALUES (?, ?, ?)
        ON CONFLICT (origin, account_id) DO UPDATE SET cursor = excluded.cursor
        """.trimIndent(),
    ).use {
        it.bindScope(scope)
        it.bindText(3, cursor)
        it.step()
    }
}

private fun SQLiteConnection.deleteMeals(scope: CacheScope) {
    prepare("DELETE FROM synced_meal WHERE origin = ? AND account_id = ?").use {
        it.bindScope(scope)
        it.step()
    }
}

private fun SQLiteConnection.execute(sql: String) {
    prepare(sql).use { it.step() }
}

private fun <T> SQLiteConnection.writeTransaction(block: () -> T): T {
    execute("BEGIN IMMEDIATE")
    try {
        val result = block()
        execute("COMMIT")
        return result
    } catch (failure: Throwable) {
        try {
            execute("ROLLBACK")
        } catch (rollbackFailure: Exception) {
            failure.addSuppressed(rollbackFailure)
        }
        throw failure
    }
}
