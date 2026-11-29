package app.history.android

import android.content.Context
import android.util.Base64
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import java.security.KeyStore
import java.util.UUID
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class KeystoreSessionVaultTest {
    @Test
    fun sealedSessionSurvivesReopenAndRejectsCorruption() {
        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val namespace = "session-test-${UUID.randomUUID()}"
        val preferences = context.getSharedPreferences(namespace, Context.MODE_PRIVATE)
        val vault = KeystoreSessionVault(context, namespace, namespace)
        val session = "synthetic-session-test"
        try {
            assertTrue(vault.write(session))
            val first = preferences.getString("sealed_session", null)!!
            assertFalse(String(Base64.decode(first, Base64.NO_WRAP), Charsets.ISO_8859_1).contains(session))
            assertTrue(vault.write(session))
            val second = preferences.getString("sealed_session", null)!!
            assertNotEquals(first, second)

            val reopened = KeystoreSessionVault(context, namespace, namespace)
            assertEquals(session, reopened.read())

            val damaged = Base64.decode(second, Base64.NO_WRAP)
            damaged[damaged.lastIndex] = (damaged.last().toInt() xor 1).toByte()
            assertTrue(preferences.edit().putString("sealed_session", Base64.encodeToString(damaged, Base64.NO_WRAP)).commit())
            assertNull(reopened.read())

            assertTrue(reopened.write(session))
            assertTrue(reopened.remove())
            assertNull(KeystoreSessionVault(context, namespace, namespace).read())
        } finally {
            context.deleteSharedPreferences(namespace)
            KeyStore.getInstance("AndroidKeyStore").apply {
                load(null)
                deleteEntry(namespace)
            }
        }
    }
}
