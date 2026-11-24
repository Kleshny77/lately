package app.history.android

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import app.history.core.SessionVault
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

internal class KeystoreSessionVault(
    context: Context,
    storageName: String = "session_vault",
    private val keyAlias: String = "app.history.session",
) : SessionVault {
    private val preferences = context.getSharedPreferences(storageName, Context.MODE_PRIVATE)

    @Synchronized
    override fun read(): String? = runCatching {
        val stored = preferences.getString(SEALED_SESSION, null) ?: return@runCatching null
        val sealed = Base64.decode(stored, Base64.NO_WRAP)
        require(sealed.size > 1 + IV_BYTES + TAG_BITS / Byte.SIZE_BITS)
        require(sealed[0] == RECORD_VERSION)
        val key = loadKey() ?: return@runCatching null
        val iv = sealed.copyOfRange(1, 1 + IV_BYTES)
        val cipher = Cipher.getInstance(TRANSFORMATION)
        cipher.init(Cipher.DECRYPT_MODE, key, GCMParameterSpec(TAG_BITS, iv))
        cipher.doFinal(sealed, 1 + IV_BYTES, sealed.size - 1 - IV_BYTES).decodeToString()
    }.getOrNull()

    @Synchronized
    override fun write(value: String): Boolean = runCatching {
        require(value.isNotEmpty())
        val cipher = Cipher.getInstance(TRANSFORMATION)
        cipher.init(Cipher.ENCRYPT_MODE, loadKey() ?: generateKey())
        val iv = cipher.iv
        require(iv.size == IV_BYTES)
        val encrypted = cipher.doFinal(value.encodeToByteArray())
        val sealed = byteArrayOf(RECORD_VERSION) + iv + encrypted
        preferences.edit().putString(SEALED_SESSION, Base64.encodeToString(sealed, Base64.NO_WRAP)).commit()
    }.getOrDefault(false)

    @Synchronized
    override fun remove(): Boolean = runCatching {
        preferences.edit().remove(SEALED_SESSION).commit()
    }.getOrDefault(false)

    private fun loadKey(): SecretKey? {
        val store = KeyStore.getInstance(KEYSTORE).apply { load(null) }
        return store.getKey(keyAlias, null) as? SecretKey
    }

    private fun generateKey(): SecretKey = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, KEYSTORE)
        .apply {
            init(
                KeyGenParameterSpec.Builder(keyAlias, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
                    .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                    .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                    .setKeySize(256)
                    .build(),
            )
        }.generateKey()

    private companion object {
        const val SEALED_SESSION = "sealed_session"
        const val KEYSTORE = "AndroidKeyStore"
        const val TRANSFORMATION = "AES/GCM/NoPadding"
        const val IV_BYTES = 12
        const val TAG_BITS = 128
        const val RECORD_VERSION: Byte = 1
    }
}
