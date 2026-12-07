import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import './types.dart';
import './zigbee-service.dart';
import './websocket_service.dart';
import './utils/device_utils.dart';
import './app_mode.dart';

/// Shows a device's firmware status and lets the user check for and install
/// OTA updates through Zigbee2MQTT.
///
/// Zigbee2MQTT keeps the status in the device state under `update`
/// ({state, installed_version, latest_version, progress, remaining}), which
/// reaches this widget through the normal device updates. Requests only start
/// an operation; their outcome arrives as an [OtaResponse].
class FirmwareUpdateWidget extends ConsumerStatefulWidget {
  final Device device;

  const FirmwareUpdateWidget({super.key, required this.device});

  /// Whether the card has anything to show for this device.
  static bool appliesTo(Device device) {
    return device.definition.supportsOta == true || device.state?['update'] is Map;
  }

  @override
  ConsumerState<FirmwareUpdateWidget> createState() => _FirmwareUpdateWidgetState();
}

class _FirmwareUpdateWidgetState extends ConsumerState<FirmwareUpdateWidget> {
  StreamSubscription<OtaResponse>? _otaSubscription;
  bool _checking = false;
  bool _starting = false;

  @override
  void initState() {
    super.initState();
    _otaSubscription = ref.read(webSocketServiceProvider).otaResponses.listen(_onOtaResponse);
  }

  @override
  void dispose() {
    _otaSubscription?.cancel();
    super.dispose();
  }

  Map<String, dynamic>? get _update {
    final update = widget.device.state?['update'];
    return update is Map ? Map<String, dynamic>.from(update) : null;
  }

  void _onOtaResponse(OtaResponse response) {
    if (response.deviceName != widget.device.friendlyName || !mounted) return;

    setState(() {
      if (response.action == 'check') _checking = false;
      if (response.action == 'update') _starting = false;
    });

    final name = DeviceUtils.getDeviceDisplayName(widget.device);
    String message;
    Color color;
    if (!response.ok) {
      message = response.error ?? 'Firmware ${response.action} failed for "$name"';
      color = Colors.red;
    } else if (response.action == 'check') {
      message = response.updateAvailable == true
          ? 'A firmware update is available for "$name"'
          : '"$name" is up to date';
      color = Colors.green;
    } else {
      message = '"$name" was updated';
      color = Colors.green;
    }
    ScaffoldMessenger.of(context).showSnackBar(
      SnackBar(content: Text(message), backgroundColor: color),
    );
  }

  Future<void> _request(String action) async {
    setState(() {
      if (action == 'check') _checking = true;
      if (action == 'update') _starting = true;
    });
    try {
      await ref.read(devicesProvider.notifier).requestOta(widget.device.friendlyName, action);
    } catch (e) {
      if (!mounted) return;
      setState(() {
        _checking = false;
        _starting = false;
      });
      ScaffoldMessenger.of(context).showSnackBar(
        SnackBar(content: Text('$e'), backgroundColor: Colors.red),
      );
    }
  }

  Future<void> _confirmUpdate() async {
    final confirmed = await showDialog<bool>(
      context: context,
      builder: (context) => AlertDialog(
        title: const Text('Update firmware'),
        content: Text(
          'Install the latest firmware on "${DeviceUtils.getDeviceDisplayName(widget.device)}"?\n\n'
          'Updates are sent slowly over Zigbee and usually take 10 to 60 minutes. '
          'Keep the device powered on until it finishes; it may restart at the end.',
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('Cancel'),
          ),
          ElevatedButton(
            onPressed: () => Navigator.of(context).pop(true),
            child: const Text('Update'),
          ),
        ],
      ),
    );
    if (confirmed == true) await _request('update');
  }

  String _formatRemaining(num seconds) {
    final minutes = (seconds / 60).round();
    if (minutes < 1) return 'less than a minute remaining';
    if (minutes == 1) return 'about 1 minute remaining';
    return 'about $minutes minutes remaining';
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final update = _update;
    final updateState = update?['state'] as String?;
    final installed = update?['installed_version'];
    final latest = update?['latest_version'];
    final progress = update?['progress'] as num?;
    final remaining = update?['remaining'] as num?;

    final updating = updateState == 'updating';
    // Once Zigbee2MQTT reports progress, the request has clearly started.
    final starting = _starting && !updating;
    final busy = _checking || starting || updating;

    String status;
    IconData icon;
    Color color;
    switch (updateState) {
      case 'available':
        status = 'Update available';
        icon = Icons.system_update;
        color = Colors.orange;
        break;
      case 'updating':
        status = 'Updating';
        icon = Icons.downloading;
        color = theme.colorScheme.primary;
        break;
      case 'scheduled':
        status = 'Update scheduled';
        icon = Icons.schedule;
        color = theme.colorScheme.primary;
        break;
      case 'idle':
        status = 'Up to date';
        icon = Icons.check_circle;
        color = Colors.green;
        break;
      default:
        status = 'Not checked yet';
        icon = Icons.help_outline;
        color = theme.colorScheme.secondary;
    }

    return Container(
      constraints: const BoxConstraints(maxWidth: 600),
      margin: const EdgeInsets.symmetric(horizontal: 16.0, vertical: 8.0),
      child: Card(
        elevation: 4,
        shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(12)),
        child: Padding(
          padding: const EdgeInsets.all(16.0),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(
                children: [
                  Icon(Icons.memory, color: theme.colorScheme.primary, size: 20),
                  const SizedBox(width: 8),
                  Text(
                    'Firmware',
                    style: theme.textTheme.titleMedium?.copyWith(fontWeight: FontWeight.bold),
                  ),
                ],
              ),
              const SizedBox(height: 12),
              Row(
                children: [
                  Icon(icon, color: color, size: 20),
                  const SizedBox(width: 8),
                  Text(status, style: theme.textTheme.bodyLarge),
                ],
              ),
              if (installed != null || latest != null) ...[
                const SizedBox(height: 8),
                if (installed != null)
                  Text('Installed version: $installed', style: theme.textTheme.bodySmall),
                if (latest != null && latest != installed)
                  Text('Latest version: $latest', style: theme.textTheme.bodySmall),
              ],
              if (updating) ...[
                const SizedBox(height: 12),
                LinearProgressIndicator(value: progress != null ? progress / 100 : null),
                const SizedBox(height: 4),
                Text(
                  [
                    if (progress != null) '${progress.toStringAsFixed(1)}%',
                    if (remaining != null) _formatRemaining(remaining),
                  ].join(' · '),
                  style: theme.textTheme.bodySmall,
                ),
              ] else if (starting) ...[
                const SizedBox(height: 12),
                const LinearProgressIndicator(),
                const SizedBox(height: 4),
                Text('Starting update…', style: theme.textTheme.bodySmall),
              ],
              if (!AppMode.noConfig) ...[
                const SizedBox(height: 12),
                Wrap(
                  spacing: 8,
                  runSpacing: 8,
                  children: [
                    OutlinedButton.icon(
                      onPressed: busy ? null : () => _request('check'),
                      icon: _checking
                          ? const SizedBox(
                              width: 16,
                              height: 16,
                              child: CircularProgressIndicator(strokeWidth: 2),
                            )
                          : const Icon(Icons.refresh),
                      label: const Text('Check for update'),
                    ),
                    if (updateState == 'available')
                      ElevatedButton.icon(
                        onPressed: busy ? null : _confirmUpdate,
                        icon: const Icon(Icons.system_update),
                        label: const Text('Update'),
                      ),
                  ],
                ),
              ],
            ],
          ),
        ),
      ),
    );
  }
}
