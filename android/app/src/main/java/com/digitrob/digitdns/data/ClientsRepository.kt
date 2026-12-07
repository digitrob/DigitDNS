package com.digitrob.digitdns.data

import com.digitrob.digitdns.core.network.ClientActionBody
import com.digitrob.digitdns.core.network.ClientCreateRequest
import com.digitrob.digitdns.core.network.ClientDeviceDto
import com.digitrob.digitdns.core.network.ClientDevicesDto
import com.digitrob.digitdns.core.network.ClientDto
import com.digitrob.digitdns.core.network.ClientIconRequest
import com.digitrob.digitdns.core.network.ClientQueryCountsDto
import com.digitrob.digitdns.core.network.DeviceKindRequest
import com.digitrob.digitdns.core.network.DeviceNameRequest
import com.digitrob.digitdns.core.network.DeviceProfileRequest
import com.digitrob.digitdns.core.network.ClientUpdateRequest
import com.digitrob.digitdns.core.network.ClientsApi
import com.digitrob.digitdns.domain.model.Client
import com.digitrob.digitdns.domain.model.ClientAction
import javax.inject.Inject
import javax.inject.Singleton

/**
 * Reads and writes clients over the v3 API.
 *
 * **Pagination.** The list endpoint is cursor-paged, and this repository walks every
 * page rather than returning the first. A phone screen wants a searchable full set of
 * odd names ("that Xbox account"), not the first 50 with a "load more" that a search
 * would silently miss; the installs this app targets have tens of clients, not
 * hundreds of thousands, so draining the cursor is cheap and removes an entire class
 * of "why isn't it finding it" bugs.
 *
 * The methods return domain [Client]s, not DTOs, so the derived state (quota
 * fraction, expiry) is computed exactly once, in the mapper.
 */
@Singleton
class ClientsRepository @Inject constructor(
    private val api: ClientsApi,
) {
    /**
     * Every client, following `next_cursor` to exhaustion.
     *
     * The response's server-wide `allow_all` flag rides along with the list: it is
     * the only place the clients surface exposes it, and dropping it here would
     * force a second call just to know whether per-client address lists still
     * matter.
     */
    suspend fun listAll(): ClientSnapshot {
        val all = mutableListOf<ClientDto>()
        var allowAll = false
        var cursor: String? = null
        do {
            val page = api.list(limit = PAGE_SIZE, cursor = cursor)
            all += page.items
            allowAll = page.allowAll
            cursor = page.nextCursor.takeIf { it.isNotBlank() }
        } while (cursor != null)
        return ClientSnapshot(clients = all.map(Client::from), allowAll = allowAll)
    }

    /** Per-account counts for one historical range. */
    suspend fun queryCounts(range: String): ClientQueryCountsDto = api.queryCounts(range)

    /** LAN devices for one account and one historical range. */
    suspend fun devices(id: String, range: String): ClientDevicesDto = api.devices(id, range)

    /** Set or clear one device's friendly name. */
    suspend fun renameDevice(id: String, ip: String, name: String) {
        api.renameDevice(id, DeviceNameRequest(ip = ip, name = name))
    }

    /** Set or clear one device's filtering-profile override. */
    suspend fun setDeviceProfile(id: String, ip: String, profile: String) {
        api.setDeviceProfile(id, DeviceProfileRequest(ip = ip, profile = profile))
    }

    /** Set or clear one device's pictogram kind. */
    suspend fun setDeviceKind(id: String, ip: String, kind: String) {
        api.setDeviceKind(id, DeviceKindRequest(ip = ip, kind = kind))
    }

    /** Set or clear the account's roster pictogram. */
    suspend fun setIcon(id: String, icon: String) {
        api.setIcon(id, ClientIconRequest(icon = icon))
    }

    suspend fun get(id: String): Client = Client.from(api.get(id))

    suspend fun create(request: ClientCreateRequest): Client = Client.from(api.create(request))

    suspend fun update(id: String, request: ClientUpdateRequest): Client =
        Client.from(api.patch(id, request))

    suspend fun delete(id: String) = api.delete(id)

    /**
     * Append an address to a user, or move it from the account that currently
     * owns it. The server performs the two-account move in one transaction.
     */
    suspend fun assignIp(id: String, ip: String, move: Boolean) {
        api.action(id, "assign_ip", ClientActionBody(ip = ip, move = move))
    }

    /**
     * Run a client action and return whatever the server reported back. The
     * per-action response is small and differs by action, so it is returned whole
     * rather than flattened into a domain type — `regenerate-uuid` returns the new
     * UUID, `regenerate-register-secret` the new secret, and a caller reads the field
     * it asked for.
     */
    suspend fun runAction(id: String, action: ClientAction): ActionResult {
        val body = when (action) {
            is ClientAction.Renew -> ClientActionBody(extendDays = action.extendDays)
            is ClientAction.Toggle -> ClientActionBody(enabled = action.enabled)
            is ClientAction.AddIp -> ClientActionBody(ip = action.ip)
            is ClientAction.RemoveIp -> ClientActionBody(ip = action.ip)
            ClientAction.ResetTraffic,
            ClientAction.RegenerateUuid,
            ClientAction.RegenerateRegisterSecret,
            -> ClientActionBody()
        }
        val response = api.action(id, action.wireName, body)
        return ActionResult(
            success = response.success || response.reset,
            uuid = response.uuid,
            registerSecret = response.registerSecret,
        )
    }

    private companion object {
        /** A page size below the server's 200 cap, so a page is a normal round trip. */
        const val PAGE_SIZE = 200
    }
}

/** The client list plus the server-wide access mode returned with it. */
data class ClientSnapshot(
    val clients: List<Client>,
    val allowAll: Boolean,
)

/** The union of what any client action can report back. */
data class ActionResult(
    val success: Boolean,
    /** Set by `regenerate-uuid`. */
    val uuid: String = "",
    /** Set by `regenerate-register-secret`. */
    val registerSecret: String = "",
)
