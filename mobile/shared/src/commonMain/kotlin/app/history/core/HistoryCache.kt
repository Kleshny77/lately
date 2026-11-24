package app.history.core

import androidx.sqlite.SQLiteConnection
import androidx.sqlite.SQLiteStatement
import androidx.sqlite.driver.bundled.BundledSQLiteDriver

internal class HistoryCache(private val databasePath: String) {
    private val driver = BundledSQLiteDriver()

    fun cursor(scope: CacheScope): String? = database { it.readCursor(scope) }

    fun meals(scope: CacheScope): List<MealEntry> = database { db ->
        db.prepare(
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

    fun clear(scope: CacheScope) = database { db ->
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
        block(db)
    }
}

private val upsertMeal = """
    INSERT INTO synced_meal (origin, account_id, meal_id, event_date, recorded_at, payload)
    VALUES (?, ?, ?, ?, ?, ?)
    ON CONFLICT (origin, account_id, meal_id) DO UPDATE SET
        event_date = excluded.event_date, recorded_at = excluded.recorded_at, payload = excluded.payload
""".trimIndent()

private fun SQLiteStatement.bindScope(scope: CacheScope) {
    bindText(1, scope.origin)
    bindText(2, scope.accountID)
}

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

private fun SQLiteConnection.writeTransaction(block: () -> Unit) {
    execute("BEGIN IMMEDIATE")
    try {
        block()
        execute("COMMIT")
    } catch (failure: Throwable) {
        try {
            execute("ROLLBACK")
        } catch (rollbackFailure: Exception) {
            failure.addSuppressed(rollbackFailure)
        }
        throw failure
    }
}
