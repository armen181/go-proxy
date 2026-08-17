/// Well-known model id → human display name mapping (ARCHITECTURE.md §12 +
/// §2.1). Unknown ids fall back to the id itself so the catalog is never
/// hardcoded beyond this purely cosmetic map.
const Map<String, String> modelDisplayNames = {
  'grok-4.5': 'Grok 4.5',
  'gpt-5.6-luna': 'GPT 5.6 Luna',
  'glm-5.3': 'GLM-5.3',
  'glm-5.2': 'GLM-5.2',
  'glm-5.1': 'GLM-5.1',
  'glm-5': 'GLM-5',
  'kimi-k3': 'Kimi K3',
  'kimi-k2.7-code': 'Kimi K2.7 Code',
  'kimi-k2.6': 'Kimi K2.6',
  'kimi-k2.5': 'Kimi K2.5',
  'deepseek-v4-pro': 'DeepSeek V4 Pro',
  'deepseek-v4-flash': 'DeepSeek V4 Flash',
  'mimo-v2.5': 'MiMo V2.5',
  'mimo-v2.5-pro': 'MiMo V2.5 Pro',
  'minimax-m3': 'MiniMax M3',
  'minimax-m2.7': 'MiniMax M2.7',
  'minimax-m2.5': 'MiniMax M2.5',
  'qwen3.8-max': 'Qwen3.8 Max',
  'qwen3.7-max': 'Qwen3.7 Max',
  'qwen3.7-plus': 'Qwen3.7 Plus',
  'qwen3.6-plus': 'Qwen3.6 Plus',
  'hy3': 'Hy3',
};

/// Display name for a model id, falling back to the raw id.
String modelDisplayName(String modelId) => modelDisplayNames[modelId] ?? modelId;
