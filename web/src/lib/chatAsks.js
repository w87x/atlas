// Ask-surface ownership, in one place: which pending asks the Chat page must render (so App.svelte's
// bar never double-renders them) and how many Today renders itself as big answerable cards (App.svelte's
// bar carries the overflow there; on a phone Today renders no cards, so the bar keeps everything).
export const ASKS_ON_TODAY = 4;

/** Questions asked by the open web conversation itself — rendered inline at its transcript bottom. */
export function asksForChat(asks, topic) {
  return asks.filter((a) => a.kind !== 'confirm' && a.is_chat && a.chat_channel === 'web' && (a.chat_topic || '') === topic);
}

/**
 * Questions born as tasks (`is_chat` + channel "task", no topic — the onboarding interview; anything
 * the user asked for that grew into a task). The chat page owns them: they render pinned above its
 * composer, in the open conversation, because that is where they were asked from — the App-level bar
 * excludes exactly these (see App.svelte's otherAsks).
 */
export function taskAsksForChat(asks) {
  return asks.filter((a) => a.kind !== 'confirm' && a.is_chat && a.chat_channel === 'task');
}
