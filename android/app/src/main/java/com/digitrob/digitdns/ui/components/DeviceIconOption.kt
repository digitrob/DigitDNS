package com.digitrob.digitdns.ui.components

import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.AcUnit
import androidx.compose.material.icons.filled.CleaningServices
import androidx.compose.material.icons.filled.Computer
import androidx.compose.material.icons.filled.DevicesOther
import androidx.compose.material.icons.filled.DirectionsCar
import androidx.compose.material.icons.filled.Dns
import androidx.compose.material.icons.filled.EvStation
import androidx.compose.material.icons.filled.Home
import androidx.compose.material.icons.filled.Laptop
import androidx.compose.material.icons.filled.MusicNote
import androidx.compose.material.icons.filled.Person
import androidx.compose.material.icons.filled.Print
import androidx.compose.material.icons.filled.Router
import androidx.compose.material.icons.filled.Sensors
import androidx.compose.material.icons.filled.Smartphone
import androidx.compose.material.icons.filled.Speaker
import androidx.compose.material.icons.filled.SportsEsports
import androidx.compose.material.icons.filled.Storage
import androidx.compose.material.icons.filled.Tablet
import androidx.compose.material.icons.filled.Tv
import androidx.compose.material.icons.filled.Videocam
import androidx.compose.material.icons.filled.Watch
import androidx.compose.material.icons.filled.Whatshot
import androidx.compose.runtime.Composable
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector
import com.digitrob.digitdns.ui.theme.DigitDnsTheme

/**
 * One pictogram in the shared catalog. The keys match
 * internal/service/device_kinds.go and the web panel's ICON_CATALOG, so a device
 * kind chosen on one platform renders the same shape on the other.
 */
data class DeviceIconOption(
    val key: String,
    val label: String,
    val icon: ImageVector,
    val tone: Color,
)

/** The catalog in display order, with the palette tone each kind renders in. */
@Composable
fun deviceIconOptions(): List<DeviceIconOption> {
    val colors = DigitDnsTheme.colors
    return listOf(
        DeviceIconOption("user", "User", Icons.Filled.Person, colors.deviceBlue),
        DeviceIconOption("pc", "PC", Icons.Filled.Computer, colors.deviceBlue),
        DeviceIconOption("laptop", "Laptop", Icons.Filled.Laptop, colors.deviceCyan),
        DeviceIconOption("phone", "Phone", Icons.Filled.Smartphone, colors.success),
        DeviceIconOption("tablet", "Tablet", Icons.Filled.Tablet, colors.purple),
        DeviceIconOption("watch", "Smart Watch", Icons.Filled.Watch, colors.danger),
        DeviceIconOption("tv", "TV", Icons.Filled.Tv, colors.deviceOrange),
        DeviceIconOption("server", "Server", Icons.Filled.Dns, colors.deviceCyan),
        DeviceIconOption("router", "Router", Icons.Filled.Router, colors.warning),
        DeviceIconOption("printer", "Printer", Icons.Filled.Print, colors.deviceCyan),
        DeviceIconOption("camera", "Camera", Icons.Filled.Videocam, colors.danger),
        DeviceIconOption("iot", "IoT", Icons.Filled.Sensors, colors.success),
        DeviceIconOption("speaker", "Speaker", Icons.Filled.Speaker, colors.purple),
        DeviceIconOption("home", "Home", Icons.Filled.Home, colors.success),
        DeviceIconOption("ac", "A/C", Icons.Filled.AcUnit, colors.deviceCyan),
        DeviceIconOption("heating", "Heating", Icons.Filled.Whatshot, colors.deviceOrange),
        DeviceIconOption("media", "Media", Icons.Filled.MusicNote, colors.purple),
        DeviceIconOption("car", "Car", Icons.Filled.DirectionsCar, colors.danger),
        DeviceIconOption("ev", "EV Charger", Icons.Filled.EvStation, colors.success),
        DeviceIconOption("vacuum", "Vacuum Cleaner", Icons.Filled.CleaningServices, colors.deviceCyan),
        DeviceIconOption("console", "Console", Icons.Filled.SportsEsports, colors.purple),
        DeviceIconOption("nas", "NAS", Icons.Filled.Storage, colors.deviceBlue),
        DeviceIconOption("other", "Other", Icons.Filled.DevicesOther, colors.deviceOrange),
    )
}

/**
 * Resolve a stored key, falling back to [fallback] (normally "user" in the
 * roster and "pc" in a LAN row) when the key is empty or unknown.
 */
@Composable
fun deviceIconOption(
    options: List<DeviceIconOption>,
    key: String,
    fallback: String,
): DeviceIconOption {
    options.firstOrNull { it.key == key }?.let { return it }
    return options.firstOrNull { it.key == fallback } ?: options.first()
}
