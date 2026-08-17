import 'dart:io';

import 'package:flutter/material.dart';

import '../../core/models.dart';
import '../../widgets/protocol_chip.dart';
import 'model_names.dart';

/// Upstream endpoint per protocol (ARCHITECTURE.md §2.1 + opencode.ai/docs/go).
const Map<String, String> _upstreamPath = {
  'responses': '/v1/responses',
  'chat': '/v1/chat/completions',
  'messages': '/v1/messages',
};

/// Model click detail dialog: display name + id, protocol with upstream and
/// local proxy endpoints, AI SDK package, pricing (per 1M tokens + monthly
/// allowance; all price tiers when the docs list them), the one-time opencode
/// config snippet, and routing info.
class ModelDetailDialog extends StatefulWidget {
  const ModelDetailDialog({
    super.key,
    required this.modelId,
    required this.protocol,
    required this.proxyPort,
    required this.price,
    required this.routingLabel,
    required this.servingAccount,
    this.sdkPackage,
    this.endpoint = '',
    this.tiers = const [],
    this.lanAddress,
    this.displayName,
  });

  /// Raw catalog model id (e.g. "deepseek-v4-flash").
  final String modelId;

  /// Display name override (e.g. Command Code catalog name); falls back to
  /// [modelDisplayName] when null.
  final String? displayName;

  /// Upstream protocol: "responses" | "chat" | "messages".
  final String protocol;

  /// The proxy port from settings (default 4880).
  final int proxyPort;

  /// Price row, or null when the model has no documented price.
  final ModelPrice? price;

  /// Human routing label, e.g. "pinned → Work, Personal", "Global order (*)",
  /// "Global order".
  final String routingLabel;

  /// Display name of the account currently serving the model (may be null).
  final String? servingAccount;

  /// AI SDK package from the docs catalog (e.g. "@ai-sdk/openai-compatible").
  final String? sdkPackage;

  /// Upstream endpoint from the docs catalog (e.g.
  /// "https://opencode.ai/zen/go/v1/chat/completions"). When empty the
  /// protocol-derived default is used.
  final String endpoint;

  /// All price tiers from the docs catalog (empty = flat single-tier pricing).
  final List<PriceTier> tiers;

  /// LAN IP hint (may be injected by [show] after resolution; null until then).
  final String? lanAddress;

  /// Resolves the upstream endpoint for a protocol.
  static String upstreamEndpoint(String protocol) =>
      'https://opencode.ai/zen/go${_upstreamPath[protocol] ?? _upstreamPath['chat']}';

  /// Resolves the local (this-proxy) endpoint for a protocol.
  static String localEndpoint(String protocol, int proxyPort) =>
      'http://127.0.0.1:$proxyPort${_upstreamPath[protocol] ?? _upstreamPath['chat']}';

  /// First non-loopback IPv4 address, or null when none is available.
  static Future<String?> lanIp() async {
    try {
      final interfaces = await NetworkInterface.list(
        type: InternetAddressType.IPv4,
        includeLoopback: false,
      );
      for (final iface in interfaces) {
        for (final addr in iface.addresses) {
          if (!addr.isLoopback) return addr.address;
        }
      }
    } catch (_) {
      // Platform without network info — the LAN hint is optional.
    }
    return null;
  }

  /// Prompts the dialog. The LAN-IP hint resolves asynchronously inside the
  /// dialog so the dialog opens instantly.
  static Future<void> show(
    BuildContext context, {
    required String modelId,
    required String protocol,
    required int proxyPort,
    required ModelPrice? price,
    required String routingLabel,
    required String? servingAccount,
    String? sdkPackage,
    String endpoint = '',
    List<PriceTier> tiers = const [],
    String? displayName,
  }) {
    return showDialog<void>(
      context: context,
      builder: (_) => ModelDetailDialog(
        modelId: modelId,
        protocol: protocol,
        proxyPort: proxyPort,
        price: price,
        routingLabel: routingLabel,
        servingAccount: servingAccount,
        sdkPackage: sdkPackage,
        endpoint: endpoint,
        tiers: tiers,
        displayName: displayName,
      ),
    );
  }

  @override
  State<ModelDetailDialog> createState() => _ModelDetailDialogState();
}

class _ModelDetailDialogState extends State<ModelDetailDialog> {
  String? _lanAddress;

  @override
  void initState() {
    super.initState();
    _lanAddress = widget.lanAddress;
    if (_lanAddress == null) {
      // Best-effort; the dialog is already on screen.
      ModelDetailDialog.lanIp().then((ip) {
        if (mounted && ip != null) setState(() => _lanAddress = ip);
      });
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final muted = theme.textTheme.bodySmall?.copyWith(color: Colors.grey.shade600);
    final mono = TextStyle(
      fontSize: 13,
      fontFamily: 'monospace',
      color: theme.colorScheme.onSurface,
    );

    final modelId = widget.modelId;
    final protocol = widget.protocol;
    final proxyPort = widget.proxyPort;
    final price = widget.price;
    final sdkPackage = widget.sdkPackage;
    final tiers = widget.tiers;
    final upstreamEp = widget.endpoint.isNotEmpty ? widget.endpoint : ModelDetailDialog.upstreamEndpoint(protocol);

    return AlertDialog(
      titlePadding: const EdgeInsets.fromLTRB(24, 20, 24, 4),
      contentPadding: const EdgeInsets.fromLTRB(24, 8, 24, 8),
      title: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        mainAxisSize: MainAxisSize.min,
        children: [
          Text(widget.displayName ?? modelDisplayName(modelId),
              style: const TextStyle(fontSize: 18, fontWeight: FontWeight.w700)),
          const SizedBox(height: 2),
          Text(modelId, style: mono.copyWith(color: Colors.grey.shade600)),
        ],
      ),
      content: SingleChildScrollView(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            const SizedBox(height: 4),
            _SectionLabel('Protocol & endpoints'),
            const SizedBox(height: 6),
            Row(
              children: [
                ProtocolChip(protocol: protocol),
                const SizedBox(width: 8),
                Text(protocol, style: muted),
                if (sdkPackage != null) ...[
                  const SizedBox(width: 8),
                  _SdkChip(package: sdkPackage),
                ],
              ],
            ),
            const SizedBox(height: 8),
            Text('Local (this proxy)', style: muted),
            const SizedBox(height: 2),
            SelectableText(ModelDetailDialog.localEndpoint(protocol, proxyPort),
                style: mono),
            const SizedBox(height: 8),
            Text('Upstream (opencode.ai)', style: muted),
            const SizedBox(height: 2),
            SelectableText(upstreamEp, style: mono),
            if (_lanAddress != null) ...[
              const SizedBox(height: 8),
              Text(
                'Available on your local network at '
                'http://$_lanAddress:$proxyPort if the proxy binds to 0.0.0.0.',
                style: muted,
              ),
            ],
            const SizedBox(height: 16),
            _SectionLabel('Pricing'),
            const SizedBox(height: 6),
            if (tiers.isNotEmpty)
              _TierTable(tiers: tiers, muted: muted)
            else if (price == null)
              Text('No documented public pricing.', style: muted)
            else ...[
              _PriceRow(label: 'Input', value: _money(price.input)),
              _PriceRow(label: 'Output', value: _money(price.output)),
              _PriceRow(label: 'Cache read', value: _money(price.cacheRead)),
              _PriceRow(label: 'Cache write', value: _money(price.cacheWrite)),
              const Divider(height: 14),
              _PriceRow(
                label: 'Monthly usage allowance',
                value: _money(price.u),
                emphasized: true,
              ),
            ],
            const SizedBox(height: 16),
            _SectionLabel('How to configure in opencode'),
            const SizedBox(height: 6),
            SelectableText(_configJson(proxyPort), style: mono),
            const SizedBox(height: 8),
            Text(
              'Select model `opencode-go/$modelId` in opencode. '
              'This is the only change needed once.',
              style: muted,
            ),
            const SizedBox(height: 16),
            _SectionLabel('Routing'),
            const SizedBox(height: 6),
            Text(widget.routingLabel),
            if (widget.servingAccount != null) ...[
              const SizedBox(height: 4),
              Text('Currently served by: ${widget.servingAccount}', style: muted),
            ],
          ],
        ),
      ),
      actionsPadding: const EdgeInsets.fromLTRB(24, 4, 24, 12),
      actions: [
        TextButton(
          onPressed: () => Navigator.of(context).pop(),
          child: const Text('Close'),
        ),
      ],
    );
  }

  /// The one-time opencode provider config (ARCHITECTURE.md §9).
  String _configJson(int proxyPort) =>
      '{\n  "provider": {\n    "opencode-go": {\n'
      '      "options": {\n        "baseURL": '
      '"http://127.0.0.1:$proxyPort"\n      }\n    }\n  }\n}';
}

/// Chip showing the AI SDK package (e.g. "@ai-sdk/openai-compatible").
class _SdkChip extends StatelessWidget {
  const _SdkChip({required this.package});

  final String package;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 3),
      decoration: BoxDecoration(
        color: theme.colorScheme.tertiaryContainer,
        borderRadius: BorderRadius.circular(10),
      ),
      child: Text(
        package,
        style: TextStyle(
          fontFamily: 'monospace',
          fontSize: 11,
          fontWeight: FontWeight.w600,
          color: theme.colorScheme.onTertiaryContainer,
        ),
      ),
    );
  }
}

/// Lists every price tier of a model (docs catalog). Each tier row shows the
/// label (e.g. "Peak"), Input/Output/CacheRead/CacheWrite and usage allowance.
class _TierTable extends StatelessWidget {
  const _TierTable({required this.tiers, required this.muted});

  final List<PriceTier> tiers;
  final TextStyle? muted;

  @override
  Widget build(BuildContext context) {
    return Column(
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        for (var i = 0; i < tiers.length; i++) ...[
          if (i > 0) const Divider(height: 12),
          _tierRow(tiers[i]),
        ],
        const Divider(height: 14),
        _PriceRow(
          label: 'Monthly usage allowance',
          value: _money(tiers.first.u),
          emphasized: true,
        ),
      ],
    );
  }

  Widget _tierRow(PriceTier t) {
    final label = t.label.isEmpty ? 'Default' : t.label;
    final note = t.label.toLowerCase() == 'peak'
        ? ' · peak hours 01:00–04:00 & 06:00–10:00 UTC'
        : '';
    return Column(
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        Row(
          children: [
            Expanded(
              child: Text(label, style: const TextStyle(fontWeight: FontWeight.w600)),
            ),
            Text('in ${_money(t.input)} / out ${_money(t.output)}',
                style: TextStyle(fontSize: 12)),
          ],
        ),
        if (t.cacheRead > 0 || t.cacheWrite > 0)
          Padding(
            padding: const EdgeInsets.only(top: 2),
            child: Text(
              'cache read ${_money(t.cacheRead)} · cache write ${_money(t.cacheWrite)} / 1M',
              style: TextStyle(fontSize: 12, color: Colors.grey.shade600),
            ),
          ),
        if (note.isNotEmpty)
          Padding(
            padding: const EdgeInsets.only(top: 2),
            child: Text(note.trim(), style: TextStyle(fontSize: 11, color: Colors.grey.shade600)),
          ),
      ],
    );
  }
}

class _SectionLabel extends StatelessWidget {
  const _SectionLabel(this.text);

  final String text;

  @override
  Widget build(BuildContext context) {
    return Text(
      text,
      style: TextStyle(
        fontSize: 12,
        fontWeight: FontWeight.w700,
        letterSpacing: 0.4,
        color: Theme.of(context).colorScheme.primary,
      ),
    );
  }
}

class _PriceRow extends StatelessWidget {
  const _PriceRow({required this.label, required this.value, this.emphasized = false});

  final String label;
  final String value;
  final bool emphasized;

  @override
  Widget build(BuildContext context) {
    final style = emphasized
        ? const TextStyle(fontWeight: FontWeight.w700)
        : const TextStyle();
    return Padding(
      padding: const EdgeInsets.symmetric(vertical: 1),
      child: Row(
        children: [
          Expanded(child: Text(label)),
          Text(value, style: style),
        ],
      ),
    );
  }
}

/// Renders money as `$2.00` / `$15`; a zero tier renders as `—`; values
/// below $0.01 keep their shortest form (e.g. cache read `$0.007`).
String _money(double v) {
  if (v <= 0) return '—';
  if (v == v.roundToDouble() && v < 100) return '\$${v.round()}';
  if (v < 0.01) return '\$$v';
  return '\$${v.toStringAsFixed(2)}';
}
