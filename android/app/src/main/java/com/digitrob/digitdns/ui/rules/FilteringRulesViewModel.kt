@file:Suppress("TooGenericExceptionCaught")

package com.digitrob.digitdns.ui.rules

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.digitrob.digitdns.core.network.AllowlistSourceDto
import com.digitrob.digitdns.core.network.ApiException
import com.digitrob.digitdns.core.network.FilterListDto
import com.digitrob.digitdns.core.network.FilterPresetDto
import com.digitrob.digitdns.core.network.FilterProfileDto
import com.digitrob.digitdns.core.network.FilterProfileSaveRequest
import com.digitrob.digitdns.data.FilteringRepository
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import java.io.IOException
import javax.inject.Inject

/** A blocklist or allowlist chosen in the editor but not written to the server yet. */
data class PendingBlocklist(
    val key: String,
    val name: String,
    val url: String,
    val content: String,
)

data class PendingAllowlist(
    val key: String,
    val name: String,
    val content: String,
)

/** The editable state of one filtering profile. */
data class FilteringProfileDraft(
    val id: String = "",
    val name: String = "",
    val description: String = "",
    val enabled: Boolean = true,
    val allowOnly: Boolean = false,
    val selectedListIds: Set<String> = emptySet(),
    val presetIds: Set<String> = emptySet(),
    val allowlist: String = "",
    val sources: List<AllowlistSourceDto> = emptyList(),
    val pendingBlocklists: List<PendingBlocklist> = emptyList(),
    val pendingAllowlists: List<PendingAllowlist> = emptyList(),
)

data class FilteringRulesUiState(
    val profiles: List<FilterProfileDto> = emptyList(),
    val lists: List<FilterListDto> = emptyList(),
    val presets: List<FilterPresetDto> = emptyList(),
    val isLoading: Boolean = false,
    val error: String? = null,
    val message: String? = null,
    val editorOpen: Boolean = false,
    val draft: FilteringProfileDraft? = null,
    val saving: Boolean = false,
    val editorError: String? = null,
    val deleteTarget: FilterProfileDto? = null,
    val listDeleteTarget: FilterListDto? = null,
    val addingList: Boolean = false,
)

/**
 * Filtering Rules is the Android counterpart of the web filtering-profile card:
 * named blocklist and allowlist policies assigned to users or LAN devices.
 */
@HiltViewModel
@Suppress("TooManyFunctions")
class FilteringRulesViewModel @Inject constructor(
    private val repository: FilteringRepository,
) : ViewModel() {

    private val _state = MutableStateFlow(FilteringRulesUiState())
    val state: StateFlow<FilteringRulesUiState> = _state.asStateFlow()

    init { load() }

    fun load() {
        viewModelScope.launch {
            _state.update { it.copy(isLoading = true, error = null) }
            try {
                val data = repository.profiles()
                _state.update {
                    it.copy(
                        profiles = data.profiles,
                        lists = data.lists,
                        presets = data.presets,
                        isLoading = false,
                    )
                }
            } catch (e: Throwable) {
                _state.update { it.copy(isLoading = false, error = errorText(e)) }
            }
        }
    }

    fun openNew() {
        _state.update {
            it.copy(
                editorOpen = true,
                editorError = null,
                draft = FilteringProfileDraft(),
            )
        }
    }

    fun openEdit(profile: FilterProfileDto) {
        if (profile.builtin) return
        _state.update {
            it.copy(
                editorOpen = true,
                editorError = null,
                draft = FilteringProfileDraft(
                    id = profile.id,
                    name = profile.name,
                    description = profile.description,
                    enabled = profile.enabled,
                    allowOnly = profile.allowOnly,
                    selectedListIds = profile.listIds.toSet(),
                    allowlist = profile.allowlist.joinToString("\n"),
                    sources = profile.allowlistSources,
                ),
            )
        }
    }

    fun closeEditor() = _state.update { it.copy(editorOpen = false, draft = null, editorError = null) }

    fun setName(value: String) = updateDraft { it.copy(name = value) }
    fun setDescription(value: String) = updateDraft { it.copy(description = value) }
    fun setEnabled(value: Boolean) = updateDraft { it.copy(enabled = value) }
    fun setAllowOnly(value: Boolean) = updateDraft { it.copy(allowOnly = value) }
    fun setAllowlist(value: String) = updateDraft { it.copy(allowlist = value) }
    fun setEditorError(value: String?) = _state.update { it.copy(editorError = value) }
    fun dismissMessage() = _state.update { it.copy(message = null) }
    fun dismissError() = _state.update { it.copy(error = null) }

    private fun updateDraft(block: (FilteringProfileDraft) -> FilteringProfileDraft) {
        _state.update { current ->
            val draft = current.draft ?: return@update current
            current.copy(draft = block(draft))
        }
    }

    fun toggleList(list: FilterListDto, checked: Boolean) {
        updateDraft {
            val ids = it.selectedListIds.toMutableSet()
            if (checked) ids += list.id else ids -= list.id
            it.copy(selectedListIds = ids)
        }
    }

    fun togglePreset(preset: FilterPresetDto, checked: Boolean) {
        val current = _state.value
        val installed = current.lists.firstOrNull {
            it.presetId == preset.id || (preset.url.isNotBlank() && it.url == preset.url)
        }
        updateDraft {
            if (installed != null) {
                val ids = it.selectedListIds.toMutableSet()
                if (checked) ids += installed.id else ids -= installed.id
                it.copy(selectedListIds = ids)
            } else {
                val ids = it.presetIds.toMutableSet()
                if (checked) ids += preset.id else ids -= preset.id
                it.copy(presetIds = ids)
            }
        }
    }

    @Suppress("LongMethod")
    fun save() {
        val current = _state.value
        val draft = current.draft ?: return
        if (draft.name.isBlank()) {
            _state.update { it.copy(editorError = "Enter a profile name.") }
            return
        }
        val pendingBlocklists = draft.pendingBlocklists.toList()
        val pendingAllowlists = draft.pendingAllowlists.toList()
        _state.update { it.copy(saving = true, editorError = null) }
        viewModelScope.launch {
            var profileId = draft.id
            try {
                val saved = repository.saveProfile(
                    FilterProfileSaveRequest(
                        id = draft.id,
                        name = draft.name.trim(),
                        description = draft.description.trim(),
                        enabled = draft.enabled,
                        allowOnly = draft.allowOnly,
                        listIds = draft.selectedListIds.toList(),
                        presetIds = draft.presetIds.toList(),
                        allowlist = parseLines(draft.allowlist),
                    ),
                )
                profileId = saved.profile.id.ifBlank { draft.id }
                check(profileId.isNotBlank()) { "The server did not return a profile id." }
                _state.update {
                    it.copy(draft = it.draft?.copy(id = profileId))
                }

                for (item in pendingBlocklists) {
                    repository.addList(
                        name = item.name,
                        url = item.url,
                        homepage = "",
                        content = item.content,
                        profileId = profileId,
                    )
                    _state.update {
                        it.copy(
                            draft = it.draft?.copy(
                                pendingBlocklists = it.draft.pendingBlocklists.filterNot { pending ->
                                    pending.key == item.key
                                },
                            ),
                        )
                    }
                }
                for (item in pendingAllowlists) {
                    repository.importAllowlist(profileId, item.name, item.content)
                    _state.update {
                        it.copy(
                            draft = it.draft?.copy(
                                pendingAllowlists = it.draft.pendingAllowlists.filterNot { pending ->
                                    pending.key == item.key
                                },
                            ),
                        )
                    }
                }

                val data = repository.profiles()
                _state.update {
                    it.copy(
                        profiles = data.profiles,
                        lists = data.lists,
                        presets = data.presets,
                        saving = false,
                        editorOpen = false,
                        draft = null,
                        message = "Filtering profile saved.",
                    )
                }
            } catch (e: Throwable) {
                _state.update {
                    it.copy(
                        saving = false,
                        editorError = errorText(e),
                        draft = it.draft?.copy(id = profileId),
                    )
                }
            }
        }
    }

    fun requestDelete(profile: FilterProfileDto) {
        if (!profile.builtin) _state.update { it.copy(deleteTarget = profile) }
    }

    fun cancelDelete() = _state.update { it.copy(deleteTarget = null) }

    fun confirmDelete() {
        val target = _state.value.deleteTarget ?: return
        _state.update { it.copy(deleteTarget = null) }
        viewModelScope.launch {
            try {
                repository.deleteProfile(target.id)
                val data = repository.profiles()
                _state.update {
                    it.copy(
                        profiles = data.profiles,
                        lists = data.lists,
                        presets = data.presets,
                        message = "Filtering profile deleted.",
                    )
                }
            } catch (e: Throwable) {
                _state.update { it.copy(error = errorText(e)) }
            }
        }
    }

    fun importAllowlist(name: String, content: String) {
        if (content.isBlank()) {
            _state.update { it.copy(editorError = "The allowlist file is empty.") }
            return
        }
        updateDraft {
            it.copy(
                pendingAllowlists = it.pendingAllowlists + PendingAllowlist(
                    key = java.util.UUID.randomUUID().toString(),
                    name = name.ifBlank { "Allowlist" },
                    content = content,
                ),
            )
        }
        _state.update { it.copy(editorError = null) }
    }

    fun removePendingAllowlist(key: String) = updateDraft {
        it.copy(pendingAllowlists = it.pendingAllowlists.filterNot { item -> item.key == key })
    }

    fun setSourceEnabled(source: AllowlistSourceDto, enabled: Boolean) {
        viewModelScope.launch {
            try {
                repository.setAllowlistEnabled(source.id, enabled)
                val draft = _state.value.draft
                if (draft != null) refreshDraftFromServer(draft.id)
            } catch (e: Throwable) {
                _state.update { it.copy(editorError = errorText(e)) }
            }
        }
    }

    fun requestDeleteAllowlist(source: AllowlistSourceDto) {
        _state.update {
            it.copy(
                draft = it.draft?.copy(sources = it.draft.sources.filterNot { item -> item.id == source.id }),
            )
        }
    }

    fun deleteAllowlist(source: AllowlistSourceDto) {
        viewModelScope.launch {
            try {
                repository.deleteAllowlist(source.id)
                val draft = _state.value.draft
                if (draft != null) refreshDraftFromServer(draft.id)
                _state.update { it.copy(message = "Allowlist deleted.") }
            } catch (e: Throwable) {
                _state.update { it.copy(editorError = errorText(e)) }
            }
        }
    }

    fun addCustomList(name: String, url: String, content: String) {
        val listName = name.trim().ifBlank { url.trim().ifBlank { "Custom blocklist" } }
        if (url.isBlank() && content.isBlank()) {
            _state.update { it.copy(editorError = "Enter a list URL or choose a file.") }
            return
        }
        updateDraft {
            it.copy(
                pendingBlocklists = it.pendingBlocklists + PendingBlocklist(
                    key = java.util.UUID.randomUUID().toString(),
                    name = listName,
                    url = url.trim(),
                    content = content,
                ),
            )
        }
        _state.update { it.copy(editorError = null) }
    }

    fun removePendingBlocklist(key: String) = updateDraft {
        it.copy(pendingBlocklists = it.pendingBlocklists.filterNot { item -> item.key == key })
    }

    fun requestDeleteList(list: FilterListDto) = _state.update { it.copy(listDeleteTarget = list) }

    fun cancelDeleteList() = _state.update { it.copy(listDeleteTarget = null) }

    fun confirmDeleteList() {
        val target = _state.value.listDeleteTarget ?: return
        _state.update { it.copy(listDeleteTarget = null) }
        viewModelScope.launch {
            try {
                repository.delete(target.id)
                val data = repository.profiles()
                _state.update { current ->
                    current.copy(
                        profiles = data.profiles,
                        lists = data.lists,
                        presets = data.presets,
                        draft = current.draft?.copy(
                            selectedListIds = current.draft.selectedListIds - target.id,
                        ),
                        message = "Blocklist deleted.",
                    )
                }
            } catch (e: Throwable) {
                _state.update { it.copy(error = errorText(e)) }
            }
        }
    }

    private suspend fun refreshDraftFromServer(profileId: String) {
        val data = repository.profiles()
        val profile = data.profiles.firstOrNull { it.id == profileId }
        _state.update { current ->
            current.copy(
                profiles = data.profiles,
                lists = data.lists,
                presets = data.presets,
                draft = current.draft?.copy(
                    sources = profile?.allowlistSources ?: current.draft.sources,
                ),
            )
        }
    }

    private fun parseLines(text: String): List<String> =
        text.split('\n', ',', ' ')
            .map { it.trim() }
            .filter { it.isNotEmpty() }
            .distinct()

    private fun errorText(e: Throwable): String = when (e) {
        is ApiException -> if (e.httpStatus == HTTP_NOT_FOUND) {
            "This server does not expose filtering profiles. Update the server first."
        } else {
            e.userMessage
        }
        is IOException -> e.message ?: "Could not reach the server."
        else -> e.message ?: "Request failed."
    }

    private companion object {
        const val HTTP_NOT_FOUND = 404
    }
}

/** Selected custom blocklists in the draft. */
internal fun customListCount(draft: FilteringProfileDraft, lists: List<FilterListDto>): Int =
    draft.selectedListIds.count { id -> lists.any { it.id == id && it.presetId.isBlank() } } +
        draft.pendingBlocklists.size

/** Selected presets, whether they were installed already or will be installed on save. */
internal fun presetListCount(draft: FilteringProfileDraft, lists: List<FilterListDto>): Int {
    val installed = draft.selectedListIds.count { id -> lists.any { it.id == id && it.presetId.isNotBlank() } }
    return installed + draft.presetIds.size
}

/** Enabled imported allowlists plus the manual list when it contains a domain. */
internal fun allowlistCount(draft: FilteringProfileDraft): Int =
    draft.sources.count { !it.disabled } +
        draft.pendingAllowlists.size +
        if (draft.allowlist.isNotBlank()) 1 else 0
