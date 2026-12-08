package com.digitrob.digitdns.core.security

import android.content.Context
import android.content.SharedPreferences
import androidx.security.crypto.EncryptedSharedPreferences
import androidx.security.crypto.MasterKey
import javax.inject.Inject
import javax.inject.Singleton
import timber.log.Timber

/**
 * Credentials and pinned certificates, encrypted at rest.
 *
 * `EncryptedSharedPreferences` seals both keys and values under a Keystore master
 * key, which is the platform's own answer to "I need a small secret on disk". The
 * session token is the prize here — it is a live dashboard session, so it is a far
 * more valuable theft than the host and port — and the certificate pins are secrets
 * of a sort too: writing them to a plain file would let anyone who can edit that
 * file silently MITM the app by substituting their own pin.
 *
 * A failure to open the encrypted store (a corrupted Keystore, a device that lost
 * its keys) is not fatal: the app treats it as "no saved secrets" and the operator
 * logs in again. Losing a session is recoverable; crashing on launch is not.
 */
@Singleton
@Suppress("TooManyFunctions")
class SecretStore @Inject constructor(
    private val context: Context,
) {
    private object Keys {
        const val PIN_PREFIX = "tls_pin_"

        // Credentials are keyed per saved install so two profiles do not share a
        // session. The suffix is the Connection id; the prefix keeps the keys
        // readable in a `run-as` dump during development.
        const val SESSION_TOKEN_PREFIX = "session_token_"
        const val API_KEY_PREFIX = "api_key_"
        const val SAVED_USERNAME_PREFIX = "saved_username_"
        const val SAVED_PASSWORD_PREFIX = "saved_password_"

        // The subscriber portal link is a read credential too (its path carries the
        // token), so it lives here beside the operator's session rather than in a
        // plain preference file. The registration secret is the write credential.
        //
        // A device can be signed in to several subscriptions (one account per saved
        // install, or several accounts on one install), so the credential fields are
        // keyed by a stable profile id. The id list and the active id are locators,
        // not secrets, but keeping them in the same synchronous store lets
        // SubscriberSession load its roster before the first frame.
        const val SUBSCRIBER_IDS = "subscriber_ids"
        const val SUBSCRIBER_ACTIVE_ID = "subscriber_active_id"
        const val SUBSCRIBER_LINK_PREFIX = "subscriber_link_"
        const val SUBSCRIBER_SECRET_PREFIX = "subscriber_secret_"
        const val SUBSCRIBER_LABEL_PREFIX = "subscriber_label_"
        // An operator-chosen display name, kept separately from the portal's
        // account name so a status refresh cannot overwrite it.
        const val SUBSCRIBER_CUSTOM_LABEL_PREFIX = "subscriber_custom_label_"

        // Legacy single-subscription keys, migrated under a generated id on first
        // launch so an existing install keeps its session.
        const val SUBSCRIBER_LINK = "subscriber_link"
        const val SUBSCRIBER_SECRET = "subscriber_secret"
        const val SUBSCRIBER_LABEL = "subscriber_label"

        // Legacy single-connection keys, read once so an existing install keeps its
        // session across the upgrade to multi-server, then removed.
        const val LEGACY_SESSION_TOKEN = "session_token"
        const val LEGACY_API_KEY = "api_key"
        const val LEGACY_SAVED_USERNAME = "saved_username"
        const val LEGACY_SAVED_PASSWORD = "saved_password"
    }

    private val prefs: SharedPreferences? by lazy {
        runCatching {
            val masterKey = MasterKey.Builder(context)
                .setKeyScheme(MasterKey.KeyScheme.AES256_GCM)
                .build()
            EncryptedSharedPreferences.create(
                context,
                "digitdns_secrets",
                masterKey,
                EncryptedSharedPreferences.PrefKeyEncryptionScheme.AES256_SIV,
                EncryptedSharedPreferences.PrefValueEncryptionScheme.AES256_GCM,
            )
        }.onFailure { Timber.w(it, "encrypted storage unavailable; secrets will not persist") }
            .getOrNull()
    }

    fun sessionToken(id: String): String? = prefs?.getString(Keys.SESSION_TOKEN_PREFIX + id, null)

    fun setSessionToken(id: String, token: String?) = put(Keys.SESSION_TOKEN_PREFIX + id, token)

    fun apiKey(id: String): String? = prefs?.getString(Keys.API_KEY_PREFIX + id, null)

    fun setApiKey(id: String, key: String?) = put(Keys.API_KEY_PREFIX + id, key)

    /**
     * Login credentials kept only when the operator ticks "save credentials".
     *
     * The session token alone is enough for a device that stays online, but the v3
     * session has an idle window, so a phone left alone for a day comes back to a
     * lapsed token. Replaying the password is the only way to silently re-mint it, and
     * replaying a password means *storing* one — hence the explicit opt-in. Both fields
     * are encrypted by [EncryptedSharedPreferences] like every other secret here, and
     * [clearCredentials] drops them on logout.
     */
    fun savedUsername(id: String): String? = prefs?.getString(Keys.SAVED_USERNAME_PREFIX + id, null)

    fun setSavedUsername(id: String, username: String?) = put(Keys.SAVED_USERNAME_PREFIX + id, username)

    fun savedPassword(id: String): String? = prefs?.getString(Keys.SAVED_PASSWORD_PREFIX + id, null)

    fun setSavedPassword(id: String, password: String?) = put(Keys.SAVED_PASSWORD_PREFIX + id, password)

    /** True when [id] holds a complete saved login pair, for per-install status display. */
    fun hasSavedCredentials(id: String): Boolean =
        !savedUsername(id).isNullOrBlank() && savedPassword(id) != null

    private fun put(key: String, value: String?) {
        prefs?.edit()?.apply {
            if (value == null) remove(key) else putString(key, value)
        }?.apply()
    }

    /** The saved subscription profiles, in add order. */
    fun subscriberProfileIDs(): List<String> =
        prefs?.getString(Keys.SUBSCRIBER_IDS, null)
            ?.split('\n')
            ?.map(String::trim)
            ?.filter { it.isNotEmpty() }
            ?: emptyList()

    fun setSubscriberProfileIDs(ids: List<String>) {
        val value = ids.joinToString("\n")
        put(Keys.SUBSCRIBER_IDS, value.ifBlank { null })
    }

    fun activeSubscriberID(): String? = prefs?.getString(Keys.SUBSCRIBER_ACTIVE_ID, null)

    fun setActiveSubscriberID(id: String?) = put(Keys.SUBSCRIBER_ACTIVE_ID, id)

    fun subscriberLink(id: String): String? =
        prefs?.getString(Keys.SUBSCRIBER_LINK_PREFIX + id, null)

    fun setSubscriberLink(id: String, link: String?) =
        put(Keys.SUBSCRIBER_LINK_PREFIX + id, link)

    fun subscriberSecret(id: String): String? =
        prefs?.getString(Keys.SUBSCRIBER_SECRET_PREFIX + id, null)

    fun setSubscriberSecret(id: String, secret: String?) =
        put(Keys.SUBSCRIBER_SECRET_PREFIX + id, secret)

    fun subscriberLabel(id: String): String? =
        prefs?.getString(Keys.SUBSCRIBER_LABEL_PREFIX + id, null)

    fun setSubscriberLabel(id: String, label: String?) =
        put(Keys.SUBSCRIBER_LABEL_PREFIX + id, label)

    fun subscriberCustomLabel(id: String): String? =
        prefs?.getString(Keys.SUBSCRIBER_CUSTOM_LABEL_PREFIX + id, null)

    fun setSubscriberCustomLabel(id: String, label: String?) =
        put(Keys.SUBSCRIBER_CUSTOM_LABEL_PREFIX + id, label)

    /** Forget one profile's link, secret and labels. The host pin is shared by
     * every account on that host, so it is deliberately left in place. */
    fun clearSubscriberProfile(id: String) {
        prefs?.edit()?.apply {
            remove(Keys.SUBSCRIBER_LINK_PREFIX + id)
            remove(Keys.SUBSCRIBER_SECRET_PREFIX + id)
            remove(Keys.SUBSCRIBER_LABEL_PREFIX + id)
            remove(Keys.SUBSCRIBER_CUSTOM_LABEL_PREFIX + id)
        }?.apply()
    }

    /** Sign out of every subscription on this device. Host pins are kept. */
    fun clearAllSubscriberProfiles() {
        val store = prefs ?: return
        val editor = store.edit()
        store.all.keys
            .filter {
                it.startsWith(Keys.SUBSCRIBER_LINK_PREFIX) ||
                    it.startsWith(Keys.SUBSCRIBER_SECRET_PREFIX) ||
                    it.startsWith(Keys.SUBSCRIBER_LABEL_PREFIX) ||
                    it.startsWith(Keys.SUBSCRIBER_CUSTOM_LABEL_PREFIX)
            }
            .forEach { editor.remove(it) }
        editor.remove(Keys.SUBSCRIBER_IDS)
        editor.remove(Keys.SUBSCRIBER_ACTIVE_ID)
        editor.remove(Keys.SUBSCRIBER_LINK)
        editor.remove(Keys.SUBSCRIBER_SECRET)
        editor.remove(Keys.SUBSCRIBER_LABEL)
        editor.apply()
    }

    /**
     * Carry a pre-multi-subscription install forward. The old single link becomes
     * the first profile under a generated id, and the legacy keys are removed.
     * Returns the new id, or null when there was nothing to migrate (or the roster
     * already exists, in which case the leftover keys are simply dropped).
     */
    fun migrateLegacySubscriberIfNeeded(): String? {
        val store = prefs ?: return null
        return store.getString(Keys.SUBSCRIBER_LINK, null)?.let { legacyLink ->
            val migrated = if (subscriberProfileIDs().isEmpty()) {
                val id = java.util.UUID.randomUUID().toString()
                setSubscriberLink(id, legacyLink)
                setSubscriberSecret(id, store.getString(Keys.SUBSCRIBER_SECRET, null))
                setSubscriberLabel(id, store.getString(Keys.SUBSCRIBER_LABEL, null))
                setSubscriberProfileIDs(listOf(id))
                setActiveSubscriberID(id)
                id
            } else {
                // A roster already exists: the legacy keys are a stale duplicate.
                null
            }
            store.edit()
                .remove(Keys.SUBSCRIBER_LINK)
                .remove(Keys.SUBSCRIBER_SECRET)
                .remove(Keys.SUBSCRIBER_LABEL)
                .apply()
            migrated
        }
    }

    fun pinnedFingerprint(host: String): String? =
        prefs?.getString(Keys.PIN_PREFIX + host, null)

    fun pinFingerprint(host: String, fingerprint: String) {
        prefs?.edit()?.putString(Keys.PIN_PREFIX + host, fingerprint)?.apply()
    }

    fun forgetFingerprint(host: String) {
        prefs?.edit()?.remove(Keys.PIN_PREFIX + host)?.apply()
    }

    /**
     * Drop every stored credential for one install — used on logout and on "forget
     * this install". The saved username/password go too: a logout that left them
     * behind would silently log the next person in, which is the opposite of what
     * logout means. The certificate pin is kept; it belongs to the host, not the
     * credential, and forgetting it would force a fresh TOFU prompt.
     */
    fun clearCredentials(id: String) {
        prefs?.edit()?.apply {
            remove(Keys.SESSION_TOKEN_PREFIX + id)
            remove(Keys.API_KEY_PREFIX + id)
            remove(Keys.SAVED_USERNAME_PREFIX + id)
            remove(Keys.SAVED_PASSWORD_PREFIX + id)
        }?.apply()
    }

    /**
     * Adopt any legacy single-connection credential under [id], then delete the legacy
     * keys. Called once when the connection store migrates a pre-multi-server install,
     * so the upgrade does not silently log the operator out.
     */
    fun adoptLegacyCredential(id: String) {
        val prefsValue = prefs ?: return
        prefsValue.edit().apply {
            prefsValue.getString(Keys.LEGACY_SESSION_TOKEN, null)?.let { putString(Keys.SESSION_TOKEN_PREFIX + id, it) }
            prefsValue.getString(Keys.LEGACY_API_KEY, null)?.let { putString(Keys.API_KEY_PREFIX + id, it) }
            prefsValue.getString(Keys.LEGACY_SAVED_USERNAME, null)?.let { putString(Keys.SAVED_USERNAME_PREFIX + id, it) }
            prefsValue.getString(Keys.LEGACY_SAVED_PASSWORD, null)?.let { putString(Keys.SAVED_PASSWORD_PREFIX + id, it) }
            remove(Keys.LEGACY_SESSION_TOKEN)
            remove(Keys.LEGACY_API_KEY)
            remove(Keys.LEGACY_SAVED_USERNAME)
            remove(Keys.LEGACY_SAVED_PASSWORD)
        }.apply()
    }
}
