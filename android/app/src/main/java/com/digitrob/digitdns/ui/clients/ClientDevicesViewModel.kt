package com.digitrob.digitdns.ui.clients

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.digitrob.digitdns.core.network.ApiException
import com.digitrob.digitdns.core.network.ClientDeviceDto
import com.digitrob.digitdns.core.network.FilterProfileDto
import com.digitrob.digitdns.data.ClientsRepository
import com.digitrob.digitdns.data.FilteringRepository
import com.digitrob.digitdns.domain.model.HistoryRange
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import java.io.IOException
import javax.inject.Inject

data class ClientDevicesUiState(
    val clientId: String = "",
    val clientName: String = "",
    val range: HistoryRange = HistoryRange.LAST_24H,
    val tracking: String = "",
    val eligible: Boolean = false,
    val devices: List<ClientDeviceDto> = emptyList(),
    val seen: List<ClientDeviceDto> = emptyList(),
    val profiles: List<FilterProfileDto> = emptyList(),
    val approximate: Boolean = false,
    val unavailable: Boolean = false,
    val isLoading: Boolean = false,
    /** The device IP a name save/remove is running for, so its row can disable. */
    val savingIp: String? = null,
    val error: String? = null,
    val message: String? = null,
)

/**
 * The LAN-device popup's state: the same roster the web card renders, resolved by
 * the server from the account's names plus the selected range's observed source
 * addresses. The list view model owns the selected range; this one mirrors it and
 * reloads only the device rows when the range chips change.
 */
@HiltViewModel
class ClientDevicesViewModel @Inject constructor(
    private val repository: ClientsRepository,
    private val filteringRepository: FilteringRepository,
) : ViewModel() {

    private val _state = MutableStateFlow(ClientDevicesUiState())
    val state: StateFlow<ClientDevicesUiState> = _state.asStateFlow()

    private var loadJob: Job? = null
    private var generation = 0L

    fun open(clientId: String, clientName: String, range: HistoryRange) {
        generation++
        loadJob?.cancel()
        _state.value = ClientDevicesUiState(
            clientId = clientId,
            clientName = clientName,
            range = range,
            isLoading = true,
        )
        load()
        loadProfiles()
    }

    fun setRange(range: HistoryRange) {
        if (_state.value.range == range) return
        _state.update { it.copy(range = range, devices = emptyList(), seen = emptyList()) }
        load()
    }

    fun dismissMessage() = _state.update { it.copy(message = null) }

    private fun loadProfiles() {
        viewModelScope.launch {
            val profiles = runCatching { filteringRepository.profiles().profiles }.getOrNull()
            if (profiles != null) {
                _state.update { it.copy(profiles = profiles) }
            }
        }
    }

    /**
     * Patch one device row without re-fetching the roster.
     *
     * A kind or profile save used to call [load] so the row would repaint from
     * the server. That replaced the whole list on every tap, which discarded an
     * unsaved friendly name in the same row (and reset every other row's draft).
     * The mutation returns no device list, so updating the one field locally is
     * both cheaper and the behaviour the operator expects.
     */
    private fun patchDevice(ip: String, transform: (ClientDeviceDto) -> ClientDeviceDto) {
        _state.update { state ->
            state.copy(devices = state.devices.map { if (it.ip == ip) transform(it) else it })
        }
    }

    fun setProfile(ip: String, profile: String) {
        val current = _state.value
        if (current.clientId.isBlank() || current.savingIp != null) return
        val previous = current.devices.firstOrNull { it.ip == ip }?.profile
        _state.update { it.copy(savingIp = ip, error = null) }
        patchDevice(ip) { it.copy(profile = profile) }
        viewModelScope.launch {
            try {
                repository.setDeviceProfile(current.clientId, ip, profile)
                _state.update { it.copy(savingIp = null, message = "Device filtering profile saved.") }
            } catch (e: ApiException) {
                patchDevice(ip) { it.copy(profile = previous.orEmpty()) }
                _state.update { it.copy(savingIp = null, error = e.userMessage) }
            } catch (e: IOException) {
                patchDevice(ip) { it.copy(profile = previous.orEmpty()) }
                _state.update { it.copy(savingIp = null, error = e.message ?: "Could not save the device profile.") }
            }
        }
    }

    fun setKind(ip: String, kind: String) {
        val current = _state.value
        if (current.clientId.isBlank() || current.savingIp != null) return
        val previous = current.devices.firstOrNull { it.ip == ip }?.kind
        _state.update { it.copy(savingIp = ip, error = null) }
        patchDevice(ip) { it.copy(kind = kind) }
        viewModelScope.launch {
            try {
                repository.setDeviceKind(current.clientId, ip, kind)
                _state.update { it.copy(savingIp = null) }
            } catch (e: ApiException) {
                patchDevice(ip) { it.copy(kind = previous.orEmpty()) }
                _state.update { it.copy(savingIp = null, error = e.userMessage) }
            } catch (e: IOException) {
                patchDevice(ip) { it.copy(kind = previous.orEmpty()) }
                _state.update { it.copy(savingIp = null, error = e.message ?: "Could not save the device pictogram.") }
            }
        }
    }

    fun setName(ip: String, name: String) {
        val current = _state.value
        if (current.clientId.isBlank() || current.savingIp != null) return
        _state.update { it.copy(savingIp = ip, error = null) }
        viewModelScope.launch {
            try {
                repository.renameDevice(current.clientId, ip, name)
                _state.update {
                    it.copy(
                        savingIp = null,
                        message = if (name.isBlank()) "Device removed." else "Device name saved.",
                    )
                }
                load()
            } catch (e: ApiException) {
                _state.update { it.copy(savingIp = null, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(savingIp = null, error = e.message ?: "Could not save the device name.") }
            }
        }
    }

    private fun load() {
        val current = _state.value
        if (current.clientId.isBlank()) return
        val id = current.clientId
        val range = current.range
        val token = ++generation
        loadJob?.cancel()
        loadJob = viewModelScope.launch {
            _state.update { it.copy(isLoading = true, error = null) }
            try {
                val data = repository.devices(id, range.wire)
                if (token != generation || _state.value.clientId != id) return@launch
                _state.update {
                    it.copy(
                        range = HistoryRange.fromWire(data.range),
                        tracking = data.tracking,
                        eligible = data.eligible,
                        devices = data.devices,
                        seen = data.seen,
                        approximate = data.approximate,
                        unavailable = data.unavailable,
                        isLoading = false,
                    )
                }
            } catch (e: ApiException) {
                if (token != generation) return@launch
                _state.update { it.copy(isLoading = false, error = e.userMessage) }
            } catch (e: IOException) {
                if (token != generation) return@launch
                _state.update { it.copy(isLoading = false, error = e.message ?: "Could not load LAN devices.") }
            }
        }
    }
}
