import { type FormEvent, useId, useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import { formatRelativeTime } from "../../lib/hub";
import type { AdminPlayer, AdminUnmappedTag, GameProfile, PlayerRole } from "../../types";
import { type ConfirmDialogOptions, useConfirmDialog } from "../ConfirmDialog";
import { StatusChip } from "../CollapsibleCard";
import {
  type Act,
  cardClass,
  inputClass,
  Menu,
  type MenuItem,
  plainButton,
  primaryButton,
  Switch,
  useIsGone,
} from "./ui";

const ROLE_LABEL: Record<PlayerRole, string> = {
  player: "",
  admin: "Admin",
  owner: "Owner",
  super_admin: "Site admin",
};

const UNLINKED_PREVIEW = 5;

export interface PlayersSectionProps {
  api: ArcadeAPI;
  players: AdminPlayer[];
  games: GameProfile[];
  unlinkedTags: AdminUnmappedTag[];
  act: Act;
}

export function PlayersSection({ api, players, games, unlinkedTags, act }: PlayersSectionProps) {
  const headingId = useId();
  const { confirm, dialog: confirmDialog } = useConfirmDialog();
  const contentId = useId();
  const [open, setOpen] = useState(true);
  const byName = (a: AdminPlayer, b: AdminPlayer) => a.display_name.localeCompare(b.display_name);
  const requests = players
    .filter((p) => p.status === "pending")
    .sort((a, b) => (a.requested_at ?? "").localeCompare(b.requested_at ?? ""));
  const members = players
    .filter((p) => p.status === "approved" || p.status === "none")
    .sort((a, b) => Number(a.role === "player") - Number(b.role === "player") || byName(a, b));
  const blocked = players.filter((p) => p.status === "blocked").sort(byName);
  const approved = members.filter((p) => p.status === "approved");
  const requestsLabel = requests.length === 1 ? "1 new request" : `${requests.length} new requests`;

  return (
    <section aria-labelledby={headingId}>
      <h2>
        <button
          type="button"
          aria-expanded={open}
          aria-controls={contentId}
          onClick={() => setOpen((prev) => !prev)}
          className="group flex min-h-11 w-full items-center gap-3 text-left"
        >
          <span className="min-w-0 flex-1 space-y-0.5">
            <span id={headingId} className="block text-base font-semibold text-ink">
              Players
            </span>
            <span className="block text-xs text-subtle">Access covers every cab at this arcade</span>
          </span>
          {!open && requests.length > 0 ? (
            <StatusChip label={requestsLabel} tone="warn" />
          ) : null}
          <svg
            viewBox="0 0 20 20"
            fill="currentColor"
            aria-hidden="true"
            className={`mr-4 h-5 w-5 shrink-0 text-muted transition-transform duration-200 group-hover:text-ink sm:mr-5 ${
              open ? "rotate-180" : ""
            }`}
          >
            <path
              fillRule="evenodd"
              d="M5.22 8.22a.75.75 0 0 1 1.06 0L10 11.94l3.72-3.72a.75.75 0 1 1 1.06 1.06l-4.25 4.25a.75.75 0 0 1-1.06 0L5.22 9.28a.75.75 0 0 1 0-1.06Z"
              clipRule="evenodd"
            />
          </svg>
        </button>
      </h2>

      {/* Hidden instead of removed, so that a half-typed AMPass survives closing. */}
      <div id={contentId} hidden={!open} className={open ? "mt-3 space-y-3" : undefined}>
        {requests.length > 0 ? (
          <div className="rounded-2xl border border-warn/35 bg-warn/8 shadow-xl shadow-black/25">
            <h3 className="px-4 pt-3 text-sm font-semibold text-amber-100 sm:px-5">
              {requestsLabel}
            </h3>
            <ul className="divide-y divide-warn/20">
              {requests.map((player) => (
                <RequestRow key={player.user_sub} api={api} player={player} act={act} />
              ))}
            </ul>
          </div>
        ) : null}

        <div className={cardClass}>
          <ul className="divide-y divide-border/70">
            {members.map((player) => (
              <PlayerRow
                key={player.user_sub}
                api={api}
                player={player}
                games={games}
                act={act}
                confirm={confirm}
              />
            ))}
          </ul>
          {approved.every((p) => p.role !== "player") && requests.length === 0 ? (
            <p className="border-t border-border/70 px-4 py-4 text-xs text-muted sm:px-5">
              No players yet. Share the player link from Arcade settings so they can ask for access.
            </p>
          ) : null}
        </div>

        {unlinkedTags.length > 0 ? (
          <UnlinkedTags api={api} tags={unlinkedTags} games={games} players={approved} act={act} />
        ) : null}

        {blocked.length > 0 ? (
          <details className={`group ${cardClass}`}>
            <summary className="flex min-h-11 cursor-pointer list-none items-center justify-between px-4 text-sm font-medium text-muted hover:text-ink sm:px-5 [&::-webkit-details-marker]:hidden">
              Blocked ({blocked.length})
              <span aria-hidden="true" className="transition group-open:rotate-180">
                ▾
              </span>
            </summary>
            <ul className="divide-y divide-border/70 border-t border-border/70">
              {blocked.map((player) => (
                <BlockedRow key={player.user_sub} api={api} player={player} act={act} />
              ))}
            </ul>
          </details>
        ) : null}
      </div>
      {confirmDialog}
    </section>
  );
}

function useBusy(act: Act): [boolean, Act] {
  const [busy, setBusy] = useState(false);
  return [
    busy,
    async (change) => {
      setBusy(true);
      try {
        return await act(change);
      } finally {
        setBusy(false);
      }
    },
  ];
}

interface RowProps {
  api: ArcadeAPI;
  player: AdminPlayer;
  act: Act;
}

function RequestRow({ api, player, act }: RowProps) {
  const [busy, run] = useBusy(act);
  const sub = player.user_sub;
  return (
    <li className="flex flex-wrap items-center gap-x-3 gap-y-2 px-4 py-3 sm:px-5">
      <div className="min-w-40 flex-1">
        <div className="truncate text-sm font-semibold text-ink">{player.display_name}</div>
        {player.requested_at ? (
          <div className="text-xs text-amber-100/75">
            Asked {formatRelativeTime(player.requested_at)}
          </div>
        ) : null}
      </div>
      <div className="flex items-center gap-2">
        <button
          type="button"
          disabled={busy}
          onClick={() => void run(() => api.updatePlayer(sub, { status: "approved" }))}
          className={primaryButton}
        >
          Approve
        </button>
        <button
          type="button"
          disabled={busy}
          onClick={() => void run(() => api.updatePlayer(sub, { status: "blocked" }))}
          className={plainButton}
        >
          Block
        </button>
        <Menu
          label={`More for ${player.display_name}`}
          items={[{ label: "Dismiss request", onSelect: () => void run(() => api.removePlayer(sub)) }]}
        />
      </div>
    </li>
  );
}

function BlockedRow({ api, player, act }: RowProps) {
  const [busy, run] = useBusy(act);
  return (
    <li className="flex items-center justify-between gap-3 px-4 py-2 sm:px-5">
      <span className="truncate text-sm text-muted">{player.display_name}</span>
      <button
        type="button"
        disabled={busy}
        onClick={() => void run(() => api.updatePlayer(player.user_sub, { status: "approved" }))}
        className={plainButton}
      >
        Unblock
      </button>
    </li>
  );
}

function PlayerRow({
  api,
  player,
  games,
  act,
  confirm,
}: RowProps & {
  games: GameProfile[];
  confirm: (options: ConfirmDialogOptions) => Promise<boolean>;
}) {
  const [busy, run] = useBusy(act);
  const isGone = useIsGone();
  const { user_sub: sub, display_name: name, role } = player;
  const approved = player.status === "approved";

  const ask = (options: ConfirmDialogOptions, change: () => Promise<unknown>) => () => {
    void confirm(options).then((confirmed) => {
      if (confirmed && !isGone()) void run(change);
    });
  };
  const items: MenuItem[] =
    role === "admin"
      ? [
          {
            label: "Remove admin role",
            danger: true,
            onSelect: ask(
              {
                title: "Remove admin role?",
                message: `Remove ${name} as an admin of this arcade?`,
                confirmLabel: "Remove admin",
              },
              () => api.removeArcadeAdmin(sub),
            ),
          },
        ]
      : role === "player"
        ? [
            ...(approved
              ? [
                  {
                    label: "Make admin",
                    onSelect: ask(
                      {
                        title: `Make ${name} an admin?`,
                        message: "They can then change everything on this page.",
                        confirmLabel: "Make admin",
                        tone: "warn",
                      },
                      () => api.addArcadeAdmin(sub),
                    ),
                  },
                ]
              : []),
            {
              label: "Block",
              danger: true,
              onSelect: () => void run(() => api.updatePlayer(sub, { status: "blocked" })),
            },
            {
              label: "Remove",
              danger: true,
              onSelect: ask(
                {
                  title: `Remove ${name}?`,
                  message: "This also unlinks their AMPass. They can ask to join again.",
                  confirmLabel: "Remove",
                },
                () => api.removePlayer(sub),
              ),
            },
          ]
        : [];

  return (
    <li className="flex items-start gap-2 px-4 py-3 sm:items-center sm:px-5">
      <div className="flex min-w-0 flex-1 flex-col gap-1 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
        <div className="min-w-0 sm:flex-1">
          <div className="flex items-center gap-2">
            <span className="truncate text-sm font-semibold text-ink">{name}</span>
            {role !== "player" ? (
              <span className="shrink-0 rounded-full border border-accent/40 bg-accent/15 px-2 py-0.5 text-[11px] font-medium text-indigo-200">
                {ROLE_LABEL[role]}
              </span>
            ) : null}
          </div>
          {games.map((game) => (
            <TagEditor
              key={game.id}
              name={name}
              game={games.length > 1 ? game.name : ""}
              tag={player.game_tags?.[game.id] ?? ""}
              onSave={(tag) => act(() => api.setMemberGameTag(sub, game.id, tag))}
            />
          ))}
        </div>
        {role !== "player" ? (
          <span className="shrink-0 text-xs text-subtle">Full access</span>
        ) : approved ? (
          <div className="flex shrink-0 gap-5">
            <Switch
              label="Auto-save"
              checked={player.auto_save}
              onChange={(on) => act(() => api.updatePlayer(sub, { auto_save: on }))}
            />
            <Switch
              label="Live view"
              checked={player.live_view}
              onChange={(on) => act(() => api.updatePlayer(sub, { live_view: on }))}
            />
          </div>
        ) : (
          <button
            type="button"
            disabled={busy}
            onClick={() => void run(() => api.updatePlayer(sub, { status: "approved" }))}
            className={`${plainButton} shrink-0 self-start`}
          >
            Give access
          </button>
        )}
      </div>
      {items.length > 0 ? (
        <Menu label={`More for ${name}`} items={items} />
      ) : (
        <span className="w-11 shrink-0" aria-hidden="true" />
      )}
    </li>
  );
}

function TagEditor({
  name,
  game,
  tag,
  onSave,
}: {
  name: string;
  /** Shown only when the arcade can detect more than one game. */
  game: string;
  tag: string;
  onSave: (tag: string) => Promise<boolean>;
}) {
  const [draft, setDraft] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  if (draft === null) {
    return (
      <button
        type="button"
        aria-label={`Edit AMPass of ${name}`}
        onClick={() => setDraft(tag)}
        className="-mx-1 inline-flex min-h-8 pointer-coarse:min-h-11 max-w-full items-center gap-1.5 rounded-md px-1 text-xs text-muted transition hover:text-ink"
      >
        {game ? <span className="text-subtle">{game}</span> : null}
        {tag ? (
          <span className="truncate font-mono">{tag}</span>
        ) : (
          <span className="underline decoration-dotted underline-offset-4">Link AMPass</span>
        )}
      </button>
    );
  }

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setSaving(true);
    const saved = await onSave(draft.trim());
    setSaving(false);
    if (saved) setDraft(null);
  };
  return (
    <form onSubmit={(e) => void submit(e)} className="mt-1.5 flex flex-wrap items-center gap-2">
      <input
        autoFocus
        type="text"
        maxLength={32}
        value={draft}
        aria-label={`AMPass of ${name}`}
        placeholder="NAME#1234"
        onChange={(e) => setDraft(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Escape") setDraft(null);
        }}
        className={`${inputClass} max-w-44 font-mono uppercase placeholder:normal-case`}
      />
      <button type="submit" disabled={saving || draft.trim() === tag} className={primaryButton}>
        {tag && !draft.trim() ? "Unlink" : "Save"}
      </button>
      <button type="button" onClick={() => setDraft(null)} className={plainButton}>
        Cancel
      </button>
    </form>
  );
}

function UnlinkedTags({
  api,
  tags,
  games,
  players,
  act,
}: Omit<PlayersSectionProps, "unlinkedTags"> & { tags: AdminUnmappedTag[] }) {
  const [showAll, setShowAll] = useState(false);
  const shown = showAll ? tags : tags.slice(0, UNLINKED_PREVIEW);
  return (
    <div className={cardClass}>
      <div className="space-y-0.5 px-4 pt-3 sm:px-5">
        <h3 className="text-sm font-semibold text-ink">AMPass names nobody has linked</h3>
        <p className="text-xs text-subtle">
          Seen on your cabs. Link one to a player to save their songs.
        </p>
      </div>
      <ul className="mt-1 divide-y divide-border/70">
        {shown.map((tag) => (
          <UnlinkedRow
            key={`${tag.game_type}|${tag.tag}`}
            api={api}
            tag={tag}
            game={games.length > 1 ? games.find((g) => g.id === tag.game_type)?.name : undefined}
            players={players}
            act={act}
          />
        ))}
      </ul>
      {tags.length > shown.length ? (
        <button
          type="button"
          onClick={() => setShowAll(true)}
          className="min-h-11 w-full border-t border-border/70 text-xs font-semibold text-muted transition hover:text-ink"
        >
          Show {tags.length - shown.length} more
        </button>
      ) : null}
    </div>
  );
}

function UnlinkedRow({
  api,
  tag,
  game,
  players,
  act,
}: {
  api: ArcadeAPI;
  tag: AdminUnmappedTag;
  game?: string;
  players: AdminPlayer[];
  act: Act;
}) {
  const [sub, setSub] = useState("");
  const [busy, run] = useBusy(act);
  return (
    <li className="flex flex-wrap items-center gap-x-3 gap-y-2 px-4 py-2.5 sm:px-5">
      <div className="min-w-40 flex-1">
        <div className="truncate font-mono text-sm text-ink">{tag.tag}</div>
        <div className="text-xs text-subtle">
          {[game, tag.cab_name, formatRelativeTime(tag.last_seen_at)].filter(Boolean).join(" · ")}
        </div>
      </div>
      <div className="flex min-w-0 items-center gap-2">
        <select
          aria-label={`Player for ${tag.tag}`}
          value={sub}
          onChange={(e) => setSub(e.target.value)}
          className={`${inputClass} max-w-52`}
        >
          <option value="">Choose player…</option>
          {players.map((p) => {
            const linked = p.game_tags?.[tag.game_type];
            return (
              <option key={p.user_sub} value={p.user_sub}>
                {p.display_name}
                {linked ? ` (replaces ${linked})` : ""}
              </option>
            );
          })}
        </select>
        <button
          type="button"
          disabled={!sub || busy}
          onClick={() => void run(() => api.setMemberGameTag(sub, tag.game_type, tag.tag))}
          className={primaryButton}
        >
          Link
        </button>
      </div>
    </li>
  );
}
