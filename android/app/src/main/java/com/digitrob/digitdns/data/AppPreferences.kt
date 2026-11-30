package com.digitrob.digitdns.data

import android.content.Context
import androidx.datastore.core.DataStore
import androidx.datastore.preferences.core.Preferences
import androidx.datastore.preferences.core.edit
import androidx.datastore.preferences.core.booleanPreferencesKey
import androidx.datastore.preferences.core.stringPreferencesKey
import androidx.datastore.preferences.preferencesDataStore
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.map
import javax.inject.Inject
import javax.inject.Singleton

private val Context.appPrefsDataStore: DataStore<Preferences> by preferencesDataStore(
    name = "digitdns_app_prefs",
)

/**
 * The dashboard cards a phone can show, in the panel's own vocabulary.
 *
 * Each is its own toggle so an operator who never looks at CPU can drop it, and the
 * order is stored, not derived, so the grid can be rearranged. The enum name is the
 * stable key written to storage; renaming one would reset a user's layout, so these
 * names are effectively part of the on-disk contract.
 */
enum class DashboardCard {
    UPSTREAM_RACERS,
    QUERY_RATE,
    RAM_CACHE,
    SNI_PROXY,
    CPU_USAGE,
    RAM_USAGE,
    LIVE_TRAFFIC,
    TELEMETRY_CHART,
    RESOLVER_LATENCY,
    HISTORY_SUMMARY,
    HISTORY_CHART,
    HISTORY_TOP_DOMAINS,
    HISTORY_TOP_BLOCKED,
    HISTORY_TOP_CLIENTS,
    HISTORY_TOP_UPSTREAMS,
    HISTORY_TOP_PROTOCOLS,
    HISTORY_TOP_RELAY,
    ;

    /** Whether the card is shown by default on a fresh install. */
    val enabledByDefault: Boolean
        get() = true

    companion object {
        val defaultOrder: List<DashboardCard> = entries.toList()

        /** Cards a fresh install hides until the operator switches them on. */
        val defaultDisabled: Set<DashboardCard> = entries.filterNot { it.enabledByDefault }.toSet()

        /** Parse a stored comma-separated order, ignoring unknown names. */
        fun parseOrder(stored: String?): List<DashboardCard> {
            if (stored.isNullOrBlank()) return defaultOrder
            val known = stored.split(',').mapNotNull { name -> entries.firstOrNull { it.name == name } }
            // Any card the stored order does not name (a newly added one) is appended, so
            // an upgrade never silently hides a new card.
            return known + defaultOrder.filterNot { it in known }
        }

        /** Parse the stored disabled set, falling back to the off-by-default cards. */
        fun parseDisabled(stored: String?): Set<DashboardCard> {
            if (stored.isNullOrBlank()) return defaultDisabled
            return stored.split(',').mapNotNull { name -> entries.firstOrNull { it.name == name } }.toSet()
        }
    }
}

/**
 * Which product surface the app opens. Admin is the original dashboard; Subscriber is
 * the customer portal represented natively. The saved admin credentials survive a
 * switch to Subscriber, so going back does not require re-entering them.
 */
enum class AppMode {
    ADMIN,
    SUBSCRIBER,
    ;

    companion object {
        fun fromStored(value: String?): AppMode = entries.firstOrNull { it.name == value } ?: ADMIN
    }
}

/** The four ways the app can decide between its dark, graphite and light schemes. */
enum class ThemeMode {
    /** Follow the OS setting. The default, so the app matches the rest of the phone. */
    SYSTEM,

    DARK,

    /** Neutral graphite: a dark theme without the blue cast. */
    GREY,

    LIGHT,
    ;

    /** Resolve [SYSTEM] against the phone's current setting. */
    fun effective(systemDark: Boolean): ThemeMode =
        if (this == SYSTEM) (if (systemDark) DARK else LIGHT) else this

    /** The login quick-cycle: dark -> grey -> light -> dark, starting from the visible theme. */
    fun next(systemDark: Boolean): ThemeMode = when (effective(systemDark)) {
        SYSTEM, DARK -> GREY
        GREY -> LIGHT
        LIGHT -> DARK
    }

    companion object {
        /** Parse a stored value, falling back to [SYSTEM] for anything unrecognised. */
        fun fromStored(value: String?): ThemeMode =
            entries.firstOrNull { it.name == value } ?: SYSTEM
    }
}

/** The launcher icon the operator picked: the colour mark or its grayscale twin. */
enum class IconStyle {
    COLOR,
    GRAYSCALE,
    ;

    companion object {
        /** Parse a stored value, falling back to the colour mark. */
        fun fromStored(value: String?): IconStyle =
            entries.firstOrNull { it.name == value } ?: COLOR
    }
}

/**
 * App-level preferences that are neither secrets nor server connection data: the
 * theme, launcher icon, dashboard layout and a few local UI choices. A plain
 * Preferences DataStore, like
 * [LiveAlertsPreferences][com.digitrob.digitdns.data.LiveAlertsPreferences] — these are
 * UI choices, not credentials, so they do not belong in `SecretStore`.
 *
 * Default is [ThemeMode.SYSTEM]: the panel ships dark as its fallback, but a phone user
 * expects an app to honour the system setting until told otherwise.
 */
@Singleton
class AppPreferences @Inject constructor(
    private val context: Context,
) {
    private object Keys {
        val themeMode = stringPreferencesKey("theme_mode")
        val iconStyle = stringPreferencesKey("icon_style")
        val dashboardOrder = stringPreferencesKey("dashboard_order")
        val dashboardDisabled = stringPreferencesKey("dashboard_disabled")
        val appMode = stringPreferencesKey("app_mode")
        val subscriberActive = booleanPreferencesKey("subscriber_active")
        val biometricEnabled = booleanPreferencesKey("biometric_enabled")
        val lastSingleUpstream = stringPreferencesKey("last_single_upstream")
        val liveLogHideLanReverse = booleanPreferencesKey("live_log_hide_lan_reverse")
    }

    val appMode: Flow<AppMode> = context.appPrefsDataStore.data.map { prefs ->
        AppMode.fromStored(prefs[Keys.appMode])
    }

    suspend fun setAppMode(mode: AppMode) {
        context.appPrefsDataStore.edit { prefs -> prefs[Keys.appMode] = mode.name }
    }

    /** True while a subscriber session is open; sign-out clears it without forgetting the link. */
    val subscriberActive: Flow<Boolean> = context.appPrefsDataStore.data.map { prefs ->
        prefs[Keys.subscriberActive] ?: false
    }

    suspend fun setSubscriberActive(active: Boolean) {
        context.appPrefsDataStore.edit { prefs -> prefs[Keys.subscriberActive] = active }
    }

    /** Whether opening the app requires a biometric or device-credential check. */
    val biometricEnabled: Flow<Boolean> = context.appPrefsDataStore.data.map { prefs ->
        prefs[Keys.biometricEnabled] ?: false
    }

    suspend fun setBiometricEnabled(enabled: Boolean) {
        context.appPrefsDataStore.edit { prefs ->
            prefs[Keys.biometricEnabled] = enabled
        }
    }

    /** The resolver last chosen in Single Server mode, so toggling Pool does not lose it. */
    val lastSingleUpstream: Flow<String> = context.appPrefsDataStore.data.map { prefs ->
        prefs[Keys.lastSingleUpstream] ?: ""
    }

    suspend fun setLastSingleUpstream(address: String) {
        context.appPrefsDataStore.edit { prefs ->
            prefs[Keys.lastSingleUpstream] = address
        }
    }

    /** Hide private reverse-DNS rows from the live query log. */
    val liveLogHideLanReverse: Flow<Boolean> = context.appPrefsDataStore.data.map { prefs ->
        prefs[Keys.liveLogHideLanReverse] ?: true
    }

    suspend fun setLiveLogHideLanReverse(enabled: Boolean) {
        context.appPrefsDataStore.edit { prefs ->
            prefs[Keys.liveLogHideLanReverse] = enabled
        }
    }

    val themeMode: Flow<ThemeMode> = context.appPrefsDataStore.data.map { prefs ->
        ThemeMode.fromStored(prefs[Keys.themeMode])
    }

    suspend fun setThemeMode(mode: ThemeMode) {
        context.appPrefsDataStore.edit { prefs ->
            prefs[Keys.themeMode] = mode.name
        }
        context.getSharedPreferences("digitdns_widget", android.content.Context.MODE_PRIVATE)
            .edit()
            .putString("app_theme_mode", mode.name)
            .apply()
        // A widget set to follow the app theme must repaint now, not on the next
        // periodic update, so its look matches the change immediately.
        runCatching { com.digitrob.digitdns.core.widget.WidgetPrefs.requestRerender(context) }
    }

    /** The chosen launcher icon. The package-manager alias state is applied separately. */
    val iconStyle: Flow<IconStyle> = context.appPrefsDataStore.data.map { prefs ->
        IconStyle.fromStored(prefs[Keys.iconStyle])
    }

    suspend fun setIconStyle(style: IconStyle) {
        context.appPrefsDataStore.edit { prefs ->
            prefs[Keys.iconStyle] = style.name
        }
        context.getSharedPreferences("digitdns_widget", android.content.Context.MODE_PRIVATE)
            .edit()
            .putString("icon_style", style.name)
            .apply()
    }

    /** The saved dashboard card order, defaulting to the panel's order. */
    val dashboardOrder: Flow<List<DashboardCard>> = context.appPrefsDataStore.data.map { prefs ->
        DashboardCard.parseOrder(prefs[Keys.dashboardOrder])
    }

    /** The dashboard cards the operator has switched off. */
    val dashboardDisabled: Flow<Set<DashboardCard>> = context.appPrefsDataStore.data.map { prefs ->
        DashboardCard.parseDisabled(prefs[Keys.dashboardDisabled])
    }

    suspend fun setDashboardOrder(order: List<DashboardCard>) {
        context.appPrefsDataStore.edit { prefs ->
            prefs[Keys.dashboardOrder] = order.joinToString(",") { it.name }
        }
    }

    suspend fun setDashboardCardEnabled(card: DashboardCard, enabled: Boolean) {
        context.appPrefsDataStore.edit { prefs ->
            val current = DashboardCard.parseDisabled(prefs[Keys.dashboardDisabled]).toMutableSet()
            if (enabled) current.remove(card) else current.add(card)
            prefs[Keys.dashboardDisabled] = current.joinToString(",") { it.name }
        }
    }

    /** Clear the saved dashboard order and visibility so the built-in defaults take over. */
    suspend fun resetDashboardLayout() {
        context.appPrefsDataStore.edit { prefs ->
            prefs.remove(Keys.dashboardOrder)
            prefs.remove(Keys.dashboardDisabled)
        }
    }

    /** Put a disabled card back on, at the end of the order, when its switch is flipped. */
    suspend fun reenableDashboardCard(card: DashboardCard) = setDashboardCardEnabled(card, true)

    /** Existing disabled state for a single card, for a settings row. */
    fun isDisabled(disabled: Set<DashboardCard>, card: DashboardCard): Boolean = card in disabled
}
