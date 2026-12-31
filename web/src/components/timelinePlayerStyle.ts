export interface PlayerColorStyle {
  bar: string;
  barHover: string;
  dot: string;
  chipActive: string;
  chipIdle: string;
}

export interface PlayerColorOptions {
  label?: string;
  mapped?: boolean;
  isMe?: boolean;
  basicMode?: boolean;
  anonymized?: boolean;
}

/**
 * The server's label for someone who plays without a game account, such as an AMPass. Keep it in
 * sync with anonymousPlayerLabel in internal/cloudserver/anonymous.go.
 */
export const ANONYMOUS_PLAYER = "Anonymous player";

const ANON_STYLE: PlayerColorStyle = {
  bar: "border-emerald-400/45 bg-emerald-500/35 text-emerald-100",
  barHover: "hover:brightness-115",
  dot: "bg-emerald-400",
  chipActive: "border-emerald-400/75 bg-emerald-500/25 text-emerald-100",
  chipIdle: "border-emerald-400/35 bg-emerald-500/10 text-emerald-200 hover:bg-emerald-500/20",
};

/** For Basic Mode and players without a tag, who could be anyone. */
const NEUTRAL_STYLE: PlayerColorStyle = {
  bar: "border-border-strong/75 bg-elevated/85 text-muted",
  barHover: "hover:bg-elevated hover:text-ink",
  dot: "bg-subtle",
  chipActive: "border-border-strong bg-elevated text-ink",
  chipIdle: "border-border bg-bg/80 text-muted hover:border-border-strong hover:text-ink",
};

const ME_STYLE: PlayerColorStyle = {
  bar: "border-sky-400/70 bg-sky-500/30 text-sky-100",
  barHover: "hover:bg-sky-500/40",
  dot: "bg-sky-400",
  chipActive: "border-sky-400/80 bg-sky-500/25 text-sky-100",
  chipIdle: "border-sky-400/35 bg-sky-500/10 text-sky-200 hover:bg-sky-500/20",
};

// Static Tailwind v4 literals only so no classes get purged.
const MAPPED_PALETTE: readonly PlayerColorStyle[] = [
  {
    bar: "border-emerald-400/55 bg-emerald-500/25 text-emerald-100",
    barHover: "hover:bg-emerald-500/35",
    dot: "bg-emerald-400",
    chipActive: "border-emerald-400/75 bg-emerald-500/25 text-emerald-100",
    chipIdle: "border-emerald-400/35 bg-emerald-500/10 text-emerald-200 hover:bg-emerald-500/20",
  },
  {
    bar: "border-violet-400/55 bg-violet-500/25 text-violet-100",
    barHover: "hover:bg-violet-500/35",
    dot: "bg-violet-400",
    chipActive: "border-violet-400/75 bg-violet-500/25 text-violet-100",
    chipIdle: "border-violet-400/35 bg-violet-500/10 text-violet-200 hover:bg-violet-500/20",
  },
  {
    bar: "border-amber-400/55 bg-amber-500/25 text-amber-100",
    barHover: "hover:bg-amber-500/35",
    dot: "bg-amber-400",
    chipActive: "border-amber-400/75 bg-amber-500/25 text-amber-100",
    chipIdle: "border-amber-400/35 bg-amber-500/10 text-amber-200 hover:bg-amber-500/20",
  },
  {
    bar: "border-rose-400/55 bg-rose-500/25 text-rose-100",
    barHover: "hover:bg-rose-500/35",
    dot: "bg-rose-400",
    chipActive: "border-rose-400/75 bg-rose-500/25 text-rose-100",
    chipIdle: "border-rose-400/35 bg-rose-500/10 text-rose-200 hover:bg-rose-500/20",
  },
  {
    bar: "border-teal-400/55 bg-teal-500/25 text-teal-100",
    barHover: "hover:bg-teal-500/35",
    dot: "bg-teal-400",
    chipActive: "border-teal-400/75 bg-teal-500/25 text-teal-100",
    chipIdle: "border-teal-400/35 bg-teal-500/10 text-teal-200 hover:bg-teal-500/20",
  },
  {
    bar: "border-fuchsia-400/55 bg-fuchsia-500/25 text-fuchsia-100",
    barHover: "hover:bg-fuchsia-500/35",
    dot: "bg-fuchsia-400",
    chipActive: "border-fuchsia-400/75 bg-fuchsia-500/25 text-fuchsia-100",
    chipIdle: "border-fuchsia-400/35 bg-fuchsia-500/10 text-fuchsia-200 hover:bg-fuchsia-500/20",
  },
  {
    bar: "border-orange-400/55 bg-orange-500/25 text-orange-100",
    barHover: "hover:bg-orange-500/35",
    dot: "bg-orange-400",
    chipActive: "border-orange-400/75 bg-orange-500/25 text-orange-100",
    chipIdle: "border-orange-400/35 bg-orange-500/10 text-orange-200 hover:bg-orange-500/20",
  },
  {
    bar: "border-lime-400/55 bg-lime-500/25 text-lime-100",
    barHover: "hover:bg-lime-500/35",
    dot: "bg-lime-400",
    chipActive: "border-lime-400/75 bg-lime-500/25 text-lime-100",
    chipIdle: "border-lime-400/35 bg-lime-500/10 text-lime-200 hover:bg-lime-500/20",
  },
];

const UNMAPPED_PALETTE: readonly PlayerColorStyle[] = [
  {
    bar: "border-emerald-400/40 bg-emerald-500/14 text-emerald-100/90",
    barHover: "hover:bg-emerald-500/24",
    dot: "bg-emerald-400/80",
    chipActive: "border-emerald-400/70 bg-emerald-500/20 text-emerald-100",
    chipIdle: "border-emerald-400/30 bg-emerald-500/8 text-emerald-200/90 hover:bg-emerald-500/16",
  },
  {
    bar: "border-violet-400/40 bg-violet-500/14 text-violet-100/90",
    barHover: "hover:bg-violet-500/24",
    dot: "bg-violet-400/80",
    chipActive: "border-violet-400/70 bg-violet-500/20 text-violet-100",
    chipIdle: "border-violet-400/30 bg-violet-500/8 text-violet-200/90 hover:bg-violet-500/16",
  },
  {
    bar: "border-amber-400/40 bg-amber-500/14 text-amber-100/90",
    barHover: "hover:bg-amber-500/24",
    dot: "bg-amber-400/80",
    chipActive: "border-amber-400/70 bg-amber-500/20 text-amber-100",
    chipIdle: "border-amber-400/30 bg-amber-500/8 text-amber-200/90 hover:bg-amber-500/16",
  },
  {
    bar: "border-rose-400/40 bg-rose-500/14 text-rose-100/90",
    barHover: "hover:bg-rose-500/24",
    dot: "bg-rose-400/80",
    chipActive: "border-rose-400/70 bg-rose-500/20 text-rose-100",
    chipIdle: "border-rose-400/30 bg-rose-500/8 text-rose-200/90 hover:bg-rose-500/16",
  },
  {
    bar: "border-teal-400/40 bg-teal-500/14 text-teal-100/90",
    barHover: "hover:bg-teal-500/24",
    dot: "bg-teal-400/80",
    chipActive: "border-teal-400/70 bg-teal-500/20 text-teal-100",
    chipIdle: "border-teal-400/30 bg-teal-500/8 text-teal-200/90 hover:bg-teal-500/16",
  },
  {
    bar: "border-fuchsia-400/40 bg-fuchsia-500/14 text-fuchsia-100/90",
    barHover: "hover:bg-fuchsia-500/24",
    dot: "bg-fuchsia-400/80",
    chipActive: "border-fuchsia-400/70 bg-fuchsia-500/20 text-fuchsia-100",
    chipIdle: "border-fuchsia-400/30 bg-fuchsia-500/8 text-fuchsia-200/90 hover:bg-fuchsia-500/16",
  },
  {
    bar: "border-orange-400/40 bg-orange-500/14 text-orange-100/90",
    barHover: "hover:bg-orange-500/24",
    dot: "bg-orange-400/80",
    chipActive: "border-orange-400/70 bg-orange-500/20 text-orange-100",
    chipIdle: "border-orange-400/30 bg-orange-500/8 text-orange-200/90 hover:bg-orange-500/16",
  },
  {
    bar: "border-lime-400/40 bg-lime-500/14 text-lime-100/90",
    barHover: "hover:bg-lime-500/24",
    dot: "bg-lime-400/80",
    chipActive: "border-lime-400/70 bg-lime-500/20 text-lime-100",
    chipIdle: "border-lime-400/30 bg-lime-500/8 text-lime-200/90 hover:bg-lime-500/16",
  },
];

export function formatShortPlayerLabel(label: string): string {
  const trimmed = label.trim();
  if (!trimmed) return "";
  return trimmed
    .split(" · ")
    .map((part) => part.trim().replace(/#\d+$/, ""))
    .filter(Boolean)
    .join(" · ");
}

export function playerColorKey(opts: {
  label?: string;
  isMe?: boolean;
  basicMode?: boolean;
  anonymized?: boolean;
}): string {
  if (opts.anonymized) return "__anon__";
  const norm = (opts.label ?? "").trim().toLowerCase();
  if (opts.basicMode || norm === "basic mode") return "__basic__";
  if (opts.isMe) return "__me__";
  if (norm === ANONYMOUS_PLAYER.toLowerCase()) return "__no_tag__";
  return norm;
}

/** What to note next to a player's name on a timeline. */
export function playerBadge(p: {
  label: string;
  mapped?: boolean;
  isMe?: boolean;
  basicMode?: boolean;
}): string | undefined {
  if (p.isMe) return "You";
  // Without a tag, there is nothing to link.
  if (p.mapped || p.basicMode || p.label === ANONYMOUS_PLAYER) return undefined;
  return "Unlinked";
}

function hashFNV1a(input: string): number {
  let hash = 0x811c9dc5;
  for (let i = 0; i < input.length; i += 1) {
    hash ^= input.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  return hash >>> 0;
}

export function getPlayerColor(opts: PlayerColorOptions): PlayerColorStyle {
  if (opts.anonymized) return ANON_STYLE;
  const key = playerColorKey(opts);
  if (key === "__basic__" || key === "__no_tag__") return NEUTRAL_STYLE;
  if (key === "__me__") return ME_STYLE;
  const idx = hashFNV1a(key) % MAPPED_PALETTE.length;
  return opts.mapped === false ? UNMAPPED_PALETTE[idx] : MAPPED_PALETTE[idx];
}

/** Average letter width of the 11px labels on the timelines. */
const LABEL_CHAR_PX = 6.8;

/**
 * The padding of a label inside its segment on a timeline, or null if the segment is too narrow
 * for one. A label that does not fit is cut short. It never goes next to its segment, where
 * nothing would show what it belongs to.
 */
export function segmentLabelPadding(label: string, segmentPx: number): string | null {
  if (!label) return null;
  if (segmentPx >= Math.min(40, label.length * LABEL_CHAR_PX + 14)) return "px-1.5";
  return segmentPx >= 24 ? "px-0.5" : null;
}
