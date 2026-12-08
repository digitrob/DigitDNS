package com.digitrob.digitdns.ui.auth

import com.journeyapps.barcodescanner.CaptureActivity

/**
 * The ZXing scanner activity with a sensor orientation.
 *
 * The library manifest declares its CaptureActivity as `sensorLandscape`, so a
 * phone held upright opened a sideways scanner. This subclass is declared with
 * `fullSensor` and `ScanOptions.setOrientationLocked(false)`, which asks the
 * library to lock to the display's rotation at launch — the scanner then matches
 * the screen the operator was already using. The library's default viewfinder is
 * a square, which is exactly the framing a QR code wants.
 */
class QrCaptureActivity : CaptureActivity()
