package com.digitrob.digitdns.ui.stream

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.digitrob.digitdns.core.network.ApiException
import com.digitrob.digitdns.data.ClientsRepository
import com.digitrob.digitdns.data.ConfigRepository
import com.digitrob.digitdns.data.ConnectionStore
import com.digitrob.digitdns.domain.model.Client
import com.digitrob.digitdns.ui.clients.ClientDetailViewModel
import dagger.hilt.android.lifecycle.HiltViewModel
import java.io.IOException
import javax.inject.Inject
import kotlinx.coroutines.async
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch

/**
 * The users and subscription origin the live log needs to create a user from an
 * observed address, or to append that address to an existing user.
 *
 * It is deliberately separate from [LiveQueryLogViewModel]: the stream does not
 * need a client list on every frame, and a failed client read must not disturb
 * the feed.
 */
data class LiveClientActionsState(
    val clients: List<Client> = emptyList(),
    val origin: String = "",
    val loading: Boolean = false,
    val assigning: Boolean = false,
    val error: String? = null,
    val message: String? = null,
)

@HiltViewModel
class LiveClientActionsViewModel @Inject constructor(
    private val clientsRepository: ClientsRepository,
    private val configRepository: ConfigRepository,
    private val connectionStore: ConnectionStore,
) : ViewModel() {

    private val _state = MutableStateFlow(LiveClientActionsState())
    val state: StateFlow<LiveClientActionsState> = _state.asStateFlow()

    init {
        load()
    }

    fun load() {
        viewModelScope.launch {
            _state.update { it.copy(loading = true, error = null) }
            try {
                coroutineScope {
                    val clients = async { clientsRepository.listAll() }
                    val config = async { runCatching { configRepository.config() }.getOrNull() }
                    val connection = async { runCatching { connectionStore.active() }.getOrNull() }
                    val snapshot = clients.await()
                    val origin = config.await()?.subscriptionOrigin
                        ?.takeIf { it.isNotBlank() }
                        ?: connection.await()?.publicOrigin.orEmpty()
                    _state.update {
                        it.copy(
                            clients = snapshot.clients,
                            origin = origin,
                            loading = false,
                            error = null,
                        )
                    }
                }
            } catch (e: ApiException) {
                _state.update { it.copy(loading = false, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(loading = false, error = e.message ?: "Could not load users.") }
            }
        }
    }

    /**
     * Append [ip] to [clientID], or move it when [move] is true. The server
     * performs the two-account change atomically and rejects a device-limit or
     * CIDR-covered address; its message is shown as-is.
     */
    fun assign(
        clientID: String,
        clientName: String,
        ip: String,
        move: Boolean,
        onAssigned: (() -> Unit)? = null,
    ) {
        if (assigningNow()) return
        viewModelScope.launch {
            _state.update { it.copy(assigning = true, error = null, message = null) }
            try {
                clientsRepository.assignIp(clientID, ip, move)
                val snapshot = clientsRepository.listAll()
                _state.update {
                    it.copy(
                        clients = snapshot.clients,
                        assigning = false,
                        message = if (move) {
                            "Moved $ip to $clientName."
                        } else {
                            "Added $ip to $clientName."
                        },
                    )
                }
                onAssigned?.invoke()
            } catch (e: ApiException) {
                _state.update { it.copy(assigning = false, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update {
                    it.copy(assigning = false, error = e.message ?: "Could not assign that address.")
                }
            }
        }
    }

    fun dismissMessage() = _state.update { it.copy(message = null, error = null) }

    private fun assigningNow(): Boolean = _state.value.assigning
}

/** The two states a live-log client action can be in. */
enum class LiveClientKind { Unregistered, Registered }

/** One live-log client target, captured from the row that opened the sheet. */
data class LiveClientTarget(
    val ip: String,
    val name: String,
    val kind: LiveClientKind,
)

/** Keeps the create-dialog ViewModel key in one place for the live-log screen. */
internal const val LIVE_CREATE_VIEWMODEL_KEY: String = ClientDetailViewModel.CREATE_VIEWMODEL_KEY
