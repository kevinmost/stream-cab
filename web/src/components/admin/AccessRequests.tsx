import type { ArcadeAPI } from "../../lib/api";
import { formatRelativeTime } from "../../lib/hub";
import type { AdminPlayer } from "../../types";
import { type Act, Menu, plainButton, primaryButton, useBusy } from "./ui";

export function requestsLabel(count: number): string {
  return count === 1 ? "1 new request" : `${count} new requests`;
}

/** People waiting for access, oldest first. Shows nothing when there are none. */
export function AccessRequests({
  api,
  players,
  act,
  heading: Heading = "h3",
}: {
  api: ArcadeAPI;
  players: AdminPlayer[];
  act: Act;
  heading?: "h2" | "h3";
}) {
  if (players.length === 0) return null;
  const oldestFirst = players.toSorted((a, b) =>
    (a.requested_at ?? "").localeCompare(b.requested_at ?? ""),
  );
  return (
    <div className="rounded-2xl border border-warn/35 bg-warn/8 shadow-xl shadow-black/25">
      <Heading className="px-4 pt-3 text-sm font-semibold text-amber-100 sm:px-5">
        {requestsLabel(players.length)}
      </Heading>
      <ul className="divide-y divide-warn/20">
        {oldestFirst.map((player) => (
          <RequestRow key={player.user_sub} api={api} player={player} act={act} />
        ))}
      </ul>
    </div>
  );
}

function RequestRow({ api, player, act }: { api: ArcadeAPI; player: AdminPlayer; act: Act }) {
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
