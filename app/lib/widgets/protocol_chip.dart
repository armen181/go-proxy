import 'package:flutter/material.dart';

/// Small chip showing a model's upstream protocol
/// ("responses" | "chat" | "messages", ARCHITECTURE.md §2.1). The color gives
/// an at-a-glance cue; the label is the ground truth. Shared by the Routing
/// and Models tabs.
class ProtocolChip extends StatelessWidget {
  const ProtocolChip({super.key, required this.protocol});

  final String protocol;

  Color get _color {
    switch (protocol) {
      case 'responses':
        return Colors.indigo.shade100;
      case 'messages':
        return Colors.amber.shade100;
      default:
        return Colors.blueGrey.shade100;
    }
  }

  Color get _fg {
    switch (protocol) {
      case 'responses':
        return Colors.indigo.shade900;
      case 'messages':
        return Colors.brown.shade900;
      default:
        return Colors.blueGrey.shade900;
    }
  }

  @override
  Widget build(BuildContext context) {
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 2),
      decoration: BoxDecoration(
        color: _color,
        borderRadius: BorderRadius.circular(8),
      ),
      child: Text(
        protocol,
        style: TextStyle(
          fontSize: 11,
          fontWeight: FontWeight.w600,
          color: _fg,
          fontFamily: 'monospace',
        ),
      ),
    );
  }
}
