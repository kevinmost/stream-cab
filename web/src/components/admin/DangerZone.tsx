import { useId, useLayoutEffect, useRef, useState } from "react";
import { type ArcadeAPI, platformAPI } from "../../lib/api";
import type { AdminArcadeSettings, AdminCabSummary } from "../../types";
import { CollapsibleCard } from "../CollapsibleCard";
import { type Act, CopyRow, dangerButton, inputClass, plainButton, warnButton } from "./ui";

export interface DangerZoneProps {
  api: ArcadeAPI;
  arcade: AdminArcadeSettings;
  cabs: AdminCabSummary[];
  isOwner: boolean;
  publicURL: string;
  act: Act;
}

interface Confirmation {
  title: string;
  /** Has to be typed to unlock the button. */
  name: string;
  /** What happens once it is confirmed. */
  effects: string[];
  confirmLabel: string;
  busyLabel: string;
  tone: "warn" | "danger";
  change: () => Promise<unknown>;
}

export function DangerZone({ api, arcade, cabs, isOwner, publicURL, act }: DangerZoneProps) {
  const [open, setOpen] = useState(false);
  const [asking, setAsking] = useState<Confirmation | null>(null);
  // Kept here, so that closing the card does not lose pairing codes that are shown only once.
  const [pairCodes, setPairCodes] = useState<Record<string, { code: string; expiresAt?: string }>>(
    {},
  );

  if (cabs.length === 0 && !isOwner) return null;

  const rotateToken = (cab: AdminCabSummary) =>
    setAsking({
      title: `Rotate the token of ${cab.name}?`,
      name: cab.name,
      effects: [
        "The current token stops working right away, and the cab goes offline.",
        "You get a 15-minute single-use pairing code to reconnect the PC.",
        "While it is offline, nobody can use its live view or play its clips.",
      ],
      confirmLabel: "Revoke & get pairing code",
      busyLabel: "Rotating…",
      tone: "warn",
      change: async () => {
        const res = await api.rotateCabToken(cab.id);
        setPairCodes((prev) => ({
          ...prev,
          [cab.id]: { code: res.pairing_code ?? res.cab_token ?? "", expiresAt: res.pairing_expires_at },
        }));
      },
    });

  const deleteCab = (cab: AdminCabSummary) =>
    setAsking({
      title: `Delete ${cab.name}?`,
      name: cab.name,
      effects: [
        "The cab disconnects right away and disappears for every player.",
        "Its settings, token, and timeline of recorded songs are deleted.",
        "Clips saved from it can no longer be played or downloaded.",
        "Recordings already on the cab's PC stay there.",
        "This cannot be undone. To use the cab again, add it as a new cab.",
      ],
      confirmLabel: "Delete cab",
      busyLabel: "Deleting…",
      tone: "danger",
      change: () => api.deleteCab(cab.id),
    });

  const deleteArcade = () =>
    setAsking({
      title: `Delete ${arcade.name}?`,
      name: arcade.name,
      effects: [
        "The arcade's page stops working for every player and admin.",
        cabs.length === 0
          ? "The arcade's settings are deleted."
          : `The arcade's settings and ${cabs.length === 1 ? "its cab" : `all ${cabs.length} of its cabs`} are deleted.`,
        "Every player's access, linked game tag, and YouTube connection for this arcade are deleted.",
        "Clips saved here can no longer be played or downloaded.",
        "This cannot be undone.",
      ],
      confirmLabel: "Delete arcade",
      busyLabel: "Deleting…",
      tone: "danger",
      change: async () => {
        await platformAPI.deleteArcade(arcade.slug);
        window.location.href = "/admin";
        // Stays busy until the browser has left this page.
        await new Promise(() => {});
      },
    });

  return (
    <>
      <CollapsibleCard
        title="DANGER ZONE"
        danger
        open={open}
        onToggle={() => setOpen((prev) => !prev)}
      >
        <ul className="divide-y divide-danger/25">
          {cabs.map((cab) => (
            <li key={cab.id} className="space-y-3 py-3">
              <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
                <span className="max-w-full min-w-0 text-sm font-medium break-words text-ink">
                  {cab.name}
                </span>
                <div className="flex flex-wrap gap-2">
                  <button
                    type="button"
                    aria-label={`Rotate token of ${cab.name}`}
                    onClick={() => rotateToken(cab)}
                    className={warnButton}
                  >
                    Rotate token
                  </button>
                  <button
                    type="button"
                    aria-label={`Delete cab ${cab.name}`}
                    onClick={() => deleteCab(cab)}
                    className={dangerButton}
                  >
                    Delete cab
                  </button>
                </div>
              </div>
              {pairCodes[cab.id] ? (
                <div className="space-y-2">
                  <p className="text-xs leading-relaxed text-amber-200">
                    Token revoked for {cab.name}. On the cab&apos;s PC, run{" "}
                    <code className="font-mono text-ink">
                      stream-cab-daemon.exe pair -server-url {publicURL}
                    </code>{" "}
                    and enter this single-use pairing code
                    {pairCodes[cab.id].expiresAt
                      ? ` (valid until ${new Date(pairCodes[cab.id].expiresAt!).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })})`
                      : " (valid for 15 minutes)"}
                    :
                  </p>
                  <CopyRow text={pairCodes[cab.id].code} />
                </div>
              ) : null}
            </li>
          ))}
          {isOwner ? (
            <li className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 py-3">
              <span className="max-w-full min-w-0 text-sm font-medium break-words text-ink">
                {arcade.name} <span className="font-normal text-muted">(whole arcade)</span>
              </span>
              <button type="button" onClick={deleteArcade} className={dangerButton}>
                Delete arcade
              </button>
            </li>
          ) : null}
        </ul>
      </CollapsibleCard>
      {asking ? <ConfirmDialog {...asking} act={act} onClose={() => setAsking(null)} /> : null}
    </>
  );
}

// A page shows a run of spaces as one, so nobody could tell that they have to type more.
const squeeze = (text: string) => text.trim().replace(/\s+/g, " ");

function ConfirmDialog({
  title,
  name,
  effects,
  confirmLabel,
  busyLabel,
  tone,
  change,
  act,
  onClose,
}: Confirmation & { act: Act; onClose: () => void }) {
  const titleId = useId();
  const effectsId = useId();
  const ref = useRef<HTMLDialogElement | null>(null);
  const [busy, setBusy] = useState(false);
  const [typed, setTyped] = useState("");
  const unlocked = squeeze(typed) === squeeze(name);

  // A layout effect, because it has to close while it is still on the page to give the focus back
  // to the button that opened it.
  useLayoutEffect(() => {
    const dialog = ref.current;
    dialog?.showModal();
    return () => dialog?.close();
  }, []);

  const confirm = async () => {
    if (busy || !unlocked) return;
    setBusy(true);
    // If it fails, the page shows why. The dialog would cover that, so it closes either way.
    await act(change);
    onClose();
  };

  return (
    <dialog
      ref={ref}
      aria-labelledby={titleId}
      aria-describedby={effectsId}
      onCancel={(e) => {
        e.preventDefault();
        if (!busy) onClose();
      }}
      onClose={() => {
        // Browsers close it on a second Escape no matter what onCancel does.
        if (!ref.current?.open) onClose();
      }}
      onClick={(e) => {
        // Only the backdrop: everything inside the dialog is a child of it.
        if (e.target === e.currentTarget && !busy) onClose();
      }}
      className={`m-auto w-[calc(100%-2rem)] max-w-md rounded-2xl border bg-surface text-ink shadow-xl shadow-black/60 backdrop:bg-black/70 ${
        tone === "warn" ? "border-warn/45" : "border-danger/45"
      }`}
    >
      <div className="space-y-4 p-5">
        <h2 id={titleId} className="text-base font-semibold break-words">
          {title}
        </h2>
        <div id={effectsId} className="space-y-2 text-sm leading-relaxed text-muted">
          <p>If you confirm:</p>
          <ul className="list-disc space-y-1.5 pl-5">
            {effects.map((effect) => (
              <li key={effect}>{effect}</li>
            ))}
          </ul>
        </div>
        <form
          className="space-y-4 border-t border-border/70 pt-4"
          onSubmit={(e) => {
            e.preventDefault();
            void confirm();
          }}
        >
          <label className="block space-y-2 text-sm text-muted">
            <span className="block break-words">
              Type <strong className="font-semibold text-ink select-all">{name}</strong> to confirm.
            </span>
            <input
              type="text"
              value={typed}
              disabled={busy}
              onChange={(e) => setTyped(e.target.value)}
              autoComplete="off"
              autoCapitalize="off"
              autoCorrect="off"
              spellCheck={false}
              className={inputClass}
            />
          </label>
          <div className="flex flex-wrap justify-end gap-2">
            <button type="button" disabled={busy} onClick={onClose} className={plainButton}>
              Cancel
            </button>
            <button
              type="submit"
              disabled={busy || !unlocked}
              className={tone === "warn" ? warnButton : dangerButton}
            >
              {busy ? busyLabel : confirmLabel}
            </button>
          </div>
        </form>
      </div>
    </dialog>
  );
}
