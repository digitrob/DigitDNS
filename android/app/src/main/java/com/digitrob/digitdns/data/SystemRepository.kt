package com.digitrob.digitdns.data

import com.digitrob.digitdns.core.network.SystemApi
import com.digitrob.digitdns.core.network.UpdateModeRequest
import com.digitrob.digitdns.domain.model.UpdateProgressView
import com.digitrob.digitdns.domain.model.UpdateStatus
import javax.inject.Inject
import javax.inject.Singleton

/** The install's health summary: status string, version and exposure. */
data class SystemSummary(
    val status: String,
    val version: String,
    val display: String,
    val channel: String,
    val commit: String,
    val publicIp: String,
    val apiExposure: String,
    val apiBindList: List<String>,
)

/**
 * The install's own state. Update checking and applying are separate on purpose: the
 * check is cheap and may be polled, the apply starts a run that replaces the binary
 * and restarts the process.
 */
@Singleton
class SystemRepository @Inject constructor(
    private val api: SystemApi,
) {
    suspend fun summary(): SystemSummary {
        val dto = api.status()
        val version = dto.version
        return SystemSummary(
            status = dto.status,
            version = version?.version ?: "",
            display = version?.display ?: "",
            channel = version?.channel ?: "",
            commit = version?.commit ?: "",
            publicIp = dto.publicIp,
            apiExposure = friendlyApiExposure(dto.apiExposure, dto.apiBind, dto.apiBindList),
            apiBindList = dto.apiBindList,
        )
    }

    suspend fun checkUpdate(): UpdateStatus = UpdateStatus.from(api.checkUpdate())

    suspend fun applyUpdate(): Boolean = api.applyUpdate().started

    suspend fun updateProgress(): UpdateProgressView = UpdateProgressView.from(api.updateStatus())

    /** Persist the container-only update method and return the mode in force. */
    suspend fun setUpdateMode(mode: String): String = api.setUpdateMode(UpdateModeRequest(mode)).mode

    /** Flush the resolver cache. Returns the server's acknowledgement flag. */
    suspend fun flushCache(): Boolean = api.flushCache().flushed
}

/**
 * The About card shows what the API gate means, not the stored setting's name.
 * The server's raw `api_exposure` reads `api_bind = 0.0.0.0`, which is an
 * implementation detail in a read-only summary; the same server also sends the
 * bind rule as structured fields, so derive a short label from those.
 *
 * A newer server may already send a friendly label; anything that is not the
 * `api_bind...` spelling is passed through unchanged so this stays compatible
 * in both directions.
 */
internal fun friendlyApiExposure(raw: String, bind: String, allowlist: List<String>): String {
    val text = raw.trim()
    val rules = allowlist.map { it.trim() }.filter { it.isNotEmpty() }
    val allInterfaces = rules.any {
        it == "*" || it == "0.0.0.0" || it == "::" || it == "0.0.0.0/0" || it == "::/0"
    }
    return when {
        text.isNotEmpty() && !text.startsWith("api_bind") -> text
        allInterfaces -> "All interfaces"
        rules.size == 1 -> "Restricted: ${rules.first()}"
        rules.size > 1 -> "Restricted: ${rules.size} networks"
        else -> when (bind.trim().lowercase()) {
            "", "127.0.0.1", "::1", "localhost" -> "Local only"
            "0.0.0.0", "::", "0.0.0.0/0", "::/0", "*" -> "All interfaces"
            else -> "Restricted: ${bind.trim()}"
        }
    }
}
