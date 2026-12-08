package com.digitrob.digitdns.data

import com.digitrob.digitdns.core.security.SecretStore
import com.digitrob.digitdns.domain.model.SubscriberLink
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import java.util.UUID
import javax.inject.Inject
import javax.inject.Singleton

/**
 * One saved user subscription: the portal link (the read credential), the optional
 * out-of-band registration secret, and the account name the portal reports.
 *
 * The same shape backs the subscriber surface and the Servers roster. [saved] is
 * false for a link the operator chose not to persist; it stays available for this
 * process but the profile is gone after a relaunch.
 */
data class SubscriberProfile(
    val id: String,
    val link: SubscriberLink,
    val secret: String,
    val label: String,
    val customLabel: String,
    val saved: Boolean,
) {
    /** What the roster shows: the operator's name, then the portal's, then the host. */
    val displayLabel: String
        get() = customLabel.ifBlank { label.ifBlank { link.host } }
}

/**
 * The subscriber profiles on this device and which one the subscriber surface uses.
 *
 * A device can hold several subscriptions — one per install, or several accounts on
 * the same install — exactly like the admin side holds several server profiles. The
 * link and secret are credentials (the token in the link reads the account, the
 * secret moves its bound address), so they live in [SecretStore] keyed by a stable
 * profile id. The id list and active id are locators only.
 *
 * The admin session is independent: switching the active subscription never touches
 * the active server, which is what keeps "Switch to Admin" returning to the server
 * the operator was last using.
 */
@Singleton
class SubscriberSession @Inject constructor(
    private val secretStore: SecretStore,
) {
    private val _profiles = MutableStateFlow<List<SubscriberProfile>>(emptyList())
    val profiles: StateFlow<List<SubscriberProfile>> = _profiles.asStateFlow()

    private val _activeId = MutableStateFlow<String?>(null)
    val activeId: StateFlow<String?> = _activeId.asStateFlow()

    init {
        // The old single-link install is promoted to the first profile before the
        // roster is read, so an upgrade never asks the operator to paste the link
        // again. No-op once the keyed store exists.
        secretStore.migrateLegacySubscriberIfNeeded()
        loadPersistedProfiles()
    }

    private fun loadPersistedProfiles() {
        val loaded = secretStore.subscriberProfileIDs().mapNotNull { id ->
            val raw = secretStore.subscriberLink(id) ?: return@mapNotNull null
            val link = SubscriberLink.parse(raw) ?: return@mapNotNull null
            SubscriberProfile(
                id = id,
                link = link,
                secret = secretStore.subscriberSecret(id).orEmpty(),
                label = secretStore.subscriberLabel(id).orEmpty(),
                customLabel = secretStore.subscriberCustomLabel(id).orEmpty(),
                saved = true,
            )
        }
        _profiles.value = loaded
        val storedActive = secretStore.activeSubscriberID()
        _activeId.value = loaded.firstOrNull { it.id == storedActive }?.id
            ?: loaded.firstOrNull()?.id
    }

    private fun activeProfile(): SubscriberProfile? =
        _profiles.value.firstOrNull { it.id == _activeId.value }

    fun currentLink(): SubscriberLink? = activeProfile()?.link

    fun currentLabel(): String = activeProfile()?.label.orEmpty()

    fun secret(): String = activeProfile()?.secret.orEmpty()

    fun hasSavedLink(): Boolean = activeProfile()?.saved == true

    /** True when a secret is available for registration, saved or from this session. */
    fun hasSecret(): Boolean = activeProfile()?.secret?.isNotBlank() == true

    /** True only when the secret is on disk, for the "saved" badge. */
    fun hasSavedSecret(): Boolean = activeProfile()?.let { it.saved && it.secret.isNotBlank() } == true

    /**
     * Adopt a verified link. An account already in the roster is updated and made
     * active; a new one is appended. [save] persists the profile encrypted; without
     * it the profile lives in memory and a relaunch forgets it.
     */
    fun adopt(link: SubscriberLink, secret: String, save: Boolean): SubscriberProfile {
        val trimmedSecret = secret.trim()
        val existing = _profiles.value.firstOrNull { it.link.portalUrl == link.portalUrl }
        val profile = if (existing != null) {
            // A saved profile is never silently downgraded by an unchecked box on a
            // later visit; the operator can still remove it from the Servers list.
            existing.copy(
                link = link,
                secret = trimmedSecret.ifBlank { existing.secret },
                saved = existing.saved || save,
            )
        } else {
            SubscriberProfile(
                id = UUID.randomUUID().toString(),
                link = link,
                secret = trimmedSecret,
                label = "",
                customLabel = "",
                saved = save,
            )
        }
        _profiles.value = if (existing != null) {
            _profiles.value.map { if (it.id == profile.id) profile else it }
        } else {
            _profiles.value + profile
        }
        if (profile.saved) persist(profile)
        _activeId.value = profile.id
        secretStore.setActiveSubscriberID(profile.id)
        persistOrder()
        return profile
    }

    /** Make [id] the profile the subscriber surface opens. */
    fun switchTo(id: String): Boolean {
        if (_profiles.value.none { it.id == id }) return false
        _activeId.value = id
        secretStore.setActiveSubscriberID(id)
        return true
    }

    /** Forget one profile; the next saved profile (or none) becomes active. */
    fun remove(id: String) {
        val remaining = _profiles.value.filterNot { it.id == id }
        _profiles.value = remaining
        secretStore.clearSubscriberProfile(id)
        persistOrder()
        if (_activeId.value == id) {
            val next = remaining.firstOrNull { it.saved } ?: remaining.firstOrNull()
            _activeId.value = next?.id
            secretStore.setActiveSubscriberID(next?.id)
        }
    }

    /** Remove the profile currently shown in the subscriber surface. */
    fun forgetActive() {
        _activeId.value?.let(::remove)
    }

    /** Sign out of every subscription on this device. */
    fun forgetAll() {
        _profiles.value = emptyList()
        _activeId.value = null
        secretStore.clearAllSubscriberProfiles()
    }

    /** Keep the active link so the login form can prefill it; nothing is cleared. */
    fun endSession() = Unit

    /** Set the operator's display name for one profile. Empty restores the portal name. */
    fun rename(id: String, value: String) {
        val profile = _profiles.value.firstOrNull { it.id == id } ?: return
        val updated = profile.copy(customLabel = value.trim())
        _profiles.value = _profiles.value.map { if (it.id == updated.id) updated else it }
        if (updated.saved) secretStore.setSubscriberCustomLabel(updated.id, updated.customLabel.ifBlank { null })
    }

    /** Record the account name the portal returned. */
    fun updateLabel(value: String) {
        val active = activeProfile() ?: return
        val trimmed = value.trim()
        if (trimmed == active.label) return
        val updated = active.copy(label = trimmed)
        _profiles.value = _profiles.value.map { if (it.id == updated.id) updated else it }
        if (updated.saved) secretStore.setSubscriberLabel(updated.id, trimmed.ifBlank { null })
    }

    /** Keep a corrected registration secret, honouring the same save choice. */
    fun updateSecret(secret: String, save: Boolean) {
        val active = activeProfile() ?: return
        val trimmed = secret.trim()
        val updated = active.copy(secret = trimmed, saved = active.saved || save)
        _profiles.value = _profiles.value.map { if (it.id == updated.id) updated else it }
        if (updated.saved) persist(updated)
    }

    private fun persist(profile: SubscriberProfile) {
        secretStore.setSubscriberLink(profile.id, profile.link.portalUrl)
        secretStore.setSubscriberSecret(profile.id, profile.secret.ifBlank { null })
        secretStore.setSubscriberLabel(profile.id, profile.label.ifBlank { null })
        secretStore.setSubscriberCustomLabel(profile.id, profile.customLabel.ifBlank { null })
        persistOrder()
    }

    /** The persisted ids, in roster order. Memory-only profiles are deliberately absent. */
    private fun persistOrder() {
        secretStore.setSubscriberProfileIDs(_profiles.value.filter { it.saved }.map { it.id })
    }
}
