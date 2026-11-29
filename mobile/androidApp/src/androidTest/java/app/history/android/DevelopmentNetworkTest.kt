package app.history.android

import android.security.NetworkSecurityPolicy
import androidx.test.ext.junit.runners.AndroidJUnit4
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class DevelopmentNetworkTest {
    @Test
    fun debugCleartextIsLimitedToTheDemoAddresses() {
        val policy = NetworkSecurityPolicy.getInstance()
        for (host in listOf("10.0.2.2", "127.0.0.1", "localhost")) {
            assertTrue(policy.isCleartextTrafficPermitted(host))
        }
        assertFalse(policy.isCleartextTrafficPermitted("example.org"))
    }
}
