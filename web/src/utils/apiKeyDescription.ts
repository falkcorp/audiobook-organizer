// file: web/src/utils/apiKeyDescription.ts
// guid: 84cc6509-a3be-4cf7-a7ba-c1748b7aad7f

/**
 * The longest API key description core stores, in characters
 * (auth.MaxKeyDescriptionRunes, the same bound as a role description). Core
 * refuses a longer one, and one with a line break or other control character,
 * so the create dialog's description box is a single line capped here.
 */
export const API_KEY_DESCRIPTION_MAX_CHARS = 1024;
