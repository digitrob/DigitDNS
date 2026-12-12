package com.digitrob.digitdns.ui.rules

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.digitrob.digitdns.core.network.ApiException
import com.digitrob.digitdns.core.network.LocalZoneDto
import com.digitrob.digitdns.core.network.ResolutionSaveRequest
import com.digitrob.digitdns.core.network.ResolutionSettings
import com.digitrob.digitdns.data.SettingsRepository
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import java.io.IOException
import javax.inject.Inject

private const val MAX_LOCAL_ZONES = 50

data class LocalZoneRow(
    val suffix: String = "",
    val upstream: String = "",
    val enabled: Boolean = true,
)

data class LocalNetworkUiState(
    val zones: List<LocalZoneRow> = emptyList(),
    val loaded: Boolean = false,
    val isLoading: Boolean = false,
    val isSaving: Boolean = false,
    val saved: Boolean = false,
    val error: String? = null,
)

/**
 * LAN suffix forwarding. Saves through the resolution endpoint with every other
 * field preserved, so this screen cannot wipe the strategy, profiles or advanced
 * policy. The server validates syntax and canonicalises the upstream.
 */
@HiltViewModel
class LocalNetworkViewModel @Inject constructor(
    private val repository: SettingsRepository,
) : ViewModel() {

    private val _state = MutableStateFlow(LocalNetworkUiState())
    val state: StateFlow<LocalNetworkUiState> = _state.asStateFlow()

    private var current: ResolutionSettings? = null

    init {
        load()
    }

    fun load() {
        viewModelScope.launch {
            _state.update { it.copy(isLoading = true, error = null, saved = false) }
            try {
                val settings = repository.loadResolution()
                current = settings
                _state.update {
                    it.copy(
                        zones = settings.localZones.map { zone ->
                            LocalZoneRow(zone.suffix, zone.upstream, zone.enabled)
                        },
                        loaded = true,
                        isLoading = false,
                        error = null,
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(isLoading = false, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update {
                    it.copy(isLoading = false, error = e.message ?: "Could not load local domains.")
                }
            }
        }
    }

    fun addZone() {
        _state.update {
            if (it.zones.size >= MAX_LOCAL_ZONES) it else it.copy(
                zones = it.zones + LocalZoneRow(),
                saved = false,
                error = null,
            )
        }
    }

    fun removeZone(index: Int) {
        _state.update {
            if (index !in it.zones.indices) it else it.copy(
                zones = it.zones.filterIndexed { i, _ -> i != index },
                saved = false,
                error = null,
            )
        }
    }

    fun onSuffixChange(index: Int, value: String) = editZone(index) { it.copy(suffix = value) }
    fun onUpstreamChange(index: Int, value: String) = editZone(index) { it.copy(upstream = value) }
    fun onEnabledChange(index: Int, value: Boolean) = editZone(index) { it.copy(enabled = value) }

    private fun editZone(index: Int, block: (LocalZoneRow) -> LocalZoneRow) {
        _state.update { state ->
            if (index !in state.zones.indices) return@update state
            val next = state.zones.toMutableList()
            next[index] = block(next[index])
            state.copy(zones = next, saved = false, error = null)
        }
    }

    fun save() {
        val base = current
        if (base == null) {
            _state.update { it.copy(error = "Could not load the resolution settings — reopen this screen.") }
            return
        }
        val zones = _state.value.zones.map {
            LocalZoneDto(suffix = it.suffix.trim(), upstream = it.upstream.trim(), enabled = it.enabled)
        }
        val error = validate(zones)
        if (error != null) {
            _state.update { it.copy(error = error) }
            return
        }
        viewModelScope.launch {
            _state.update { it.copy(isSaving = true, error = null, saved = false) }
            try {
                val saved = repository.saveResolution(
                    ResolutionSaveRequest(
                        transport = base.transport,
                        transports = base.transports,
                        defaultUpstream = base.defaultUpstream,
                        defaultStrategy = base.defaultStrategy,
                        adaptiveIntervalMinutes = base.adaptiveIntervalMinutes,
                        profiles = base.profiles,
                        localZones = zones,
                        advanced = base.advanced,
                    ),
                )
                current = saved
                _state.update {
                    it.copy(
                        zones = saved.localZones.map { zone ->
                            LocalZoneRow(zone.suffix, zone.upstream, zone.enabled)
                        },
                        isSaving = false,
                        loaded = true,
                        saved = true,
                        error = null,
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(isSaving = false, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update {
                    it.copy(isSaving = false, error = e.message ?: "Could not save local domains.")
                }
            }
        }
    }

    private fun validate(zones: List<LocalZoneDto>): String? {
        val duplicate = zones
            .map { it.suffix.lowercase().removePrefix("*.").removeSuffix(".") }
            .groupingBy { it }
            .eachCount()
            .entries
            .firstOrNull { it.value > 1 }
            ?.key
        return when {
            zones.size > MAX_LOCAL_ZONES -> "Too many local domains (limit $MAX_LOCAL_ZONES)."
            zones.any { it.suffix.isBlank() } -> "Every local domain needs a suffix."
            zones.any { it.upstream.isBlank() } -> "Every local domain needs a resolver."
            duplicate != null -> "Duplicate local domain: $duplicate"
            else -> null
        }
    }
}
