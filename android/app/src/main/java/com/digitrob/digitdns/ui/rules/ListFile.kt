package com.digitrob.digitdns.ui.rules

import android.content.Context
import android.net.Uri
import android.provider.OpenableColumns
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext

internal const val MAX_UPLOAD_BYTES = 16 * 1024 * 1024

/** Read a picked text file, refusing anything over the server's upload cap. */
internal suspend fun readListFile(context: Context, uri: Uri): Pair<String, String>? =
    withContext(Dispatchers.IO) {
        runCatching {
            var name = "uploaded-list.txt"
            var size = -1L
            context.contentResolver.query(uri, null, null, null, null)?.use { cursor ->
                if (cursor.moveToFirst()) {
                    val nameColumn = cursor.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                    if (nameColumn >= 0) cursor.getString(nameColumn)?.let { name = it }
                    val sizeColumn = cursor.getColumnIndex(OpenableColumns.SIZE)
                    if (sizeColumn >= 0 && !cursor.isNull(sizeColumn)) size = cursor.getLong(sizeColumn)
                }
            }
            if (size > MAX_UPLOAD_BYTES) return@runCatching null
            val bytes = context.contentResolver.openInputStream(uri)?.use { it.readBytes() }
                ?: return@runCatching null
            if (bytes.size > MAX_UPLOAD_BYTES) return@runCatching null
            name to bytes.toString(Charsets.UTF_8)
        }.getOrNull()
    }
