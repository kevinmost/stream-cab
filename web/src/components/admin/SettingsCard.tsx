import { useMemo, useState } from "react";
import { type ArcadeAPI, platformAPI } from "../../lib/api";
import { formatExpiresIn, formatRelativeTime } from "../../lib/hub";
import { ensureTimezoneOption, getSortedTimezones } from "../../lib/timezones";
import type { AdminArcadeSettings, InviteCodeItem } from "../../types";
import { type Chip, CollapsibleCard } from "../CollapsibleCard";
import {
  type Act,
  CopyButton,
  CopyRow,
  dangerButton,
  Field,
  inputClass,
  plainButton,
  primaryButton,
} from "./ui";

export interface SettingsCardProps {
  api: ArcadeAPI;
  arcade: AdminArcadeSettings;
  invites: InviteCodeItem[];
  isOwner: boolean;
  publicURL: string;
  act: Act;
}

function isRedeemed(invite: InviteCodeItem): boolean {
  return Boolean(invite.redeemed_at && !invite.redeemed_at.startsWith("0001-"));
}

export function SettingsCard({ api, arcade, invites, isOwner, publicURL, act }: SettingsCardProps) {
  const [open, setOpen] = useState(false);
  // Only what was typed, so that a reload does not undo it.
  const [edits, setEdits] = useState<Partial<AdminArcadeSettings>>({});
  const [saving, setSaving] = useState(false);
  const [inviteLabel, setInviteLabel] = useState("");
  const [inviting, setInviting] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const form = { ...arcade, ...edits };
  const dirty =
    form.name.trim() !== arcade.name ||
    form.timezone !== arcade.timezone ||
    form.title_prefix.trim() !== arcade.title_prefix;
  const timezones = useMemo(
    () => ensureTimezoneOption(getSortedTimezones(), form.timezone || "UTC"),
    [form.timezone],
  );
  const chips: Chip[] = dirty ? [{ label: "Unsaved changes", tone: "warn" }] : [];
  const usable = invites.filter(
    (i) => !isRedeemed(i) && new Date(i.expires_at).getTime() > Date.now(),
  );
  const used = invites.filter(isRedeemed);

  const save = async () => {
    setSaving(true);
    const sent = edits;
    const saved = await act(() =>
      api.updateSettings({
        name: form.name.trim(),
        timezone: form.timezone,
        title_prefix: form.title_prefix.trim(),
      }),
    );
    setSaving(false);
    if (saved) setEdits((now) => (now === sent ? {} : now));
  };

  const invite = async () => {
    setInviting(true);
    const made = await act(() => api.createCoAdminInvite(inviteLabel.trim()));
    setInviting(false);
    if (made) setInviteLabel("");
  };

  const deleteArcade = async () => {
    if (
      !window.confirm(
        `Permanently delete "${arcade.name}" with all of its cabs and players? This cannot be undone.`,
      )
    ) {
      return;
    }
    setDeleting(true);
    const deleted = await act(async () => {
      await platformAPI.deleteArcade(arcade.slug);
      window.location.href = "/admin";
    });
    if (!deleted) setDeleting(false);
  };

  return (
    <CollapsibleCard
      title="Arcade settings"
      chips={chips}
      open={open}
      onToggle={() => setOpen((prev) => !prev)}
    >
      <div className="space-y-6">
        <div className="space-y-1.5">
          <h4 className="text-xs font-medium text-muted">Player link</h4>
          <CopyRow text={`${publicURL}/a/${encodeURIComponent(arcade.slug)}`} />
          <p className="text-xs text-subtle">Send this to players so they can ask for access.</p>
        </div>

        <form
          className="space-y-3"
          onSubmit={(e) => {
            e.preventDefault();
            void save();
          }}
        >
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Arcade name">
              <input
                type="text"
                required
                maxLength={80}
                value={form.name}
                onChange={(e) => setEdits((prev) => ({ ...prev, name: e.target.value }))}
                className={inputClass}
              />
            </Field>
            <Field label="Title for clips without a song name">
              <input
                type="text"
                maxLength={60}
                value={form.title_prefix}
                onChange={(e) => setEdits((prev) => ({ ...prev, title_prefix: e.target.value }))}
                className={inputClass}
              />
            </Field>
          </div>
          <Field label="Timezone">
            <select
              value={form.timezone}
              onChange={(e) => setEdits((prev) => ({ ...prev, timezone: e.target.value }))}
              className={inputClass}
            >
              {timezones.map((tz) => (
                <option key={tz.value} value={tz.value}>
                  {tz.label}
                </option>
              ))}
            </select>
          </Field>
          <button type="submit" disabled={!dirty || saving} className={primaryButton}>
            {saving ? "Saving…" : "Save"}
          </button>
        </form>

        <div className="space-y-3 border-t border-border/70 pt-5">
          <div>
            <h4 className="text-sm font-semibold text-ink">Invite an admin</h4>
            <p className="mt-0.5 text-xs text-subtle">
              They enter the code at {publicURL}/admin. To promote a player instead, use the menu
              next to their name.
            </p>
          </div>
          <form
            className="flex gap-2"
            onSubmit={(e) => {
              e.preventDefault();
              void invite();
            }}
          >
            <input
              type="text"
              maxLength={60}
              value={inviteLabel}
              onChange={(e) => setInviteLabel(e.target.value)}
              aria-label="Who the invite is for"
              placeholder="Who is it for? (optional)"
              className={inputClass}
            />
            <button type="submit" disabled={inviting} className={`${plainButton} shrink-0`}>
              Create code
            </button>
          </form>
          {usable.length > 0 ? (
            <ul className="divide-y divide-border/70 rounded-xl border border-border bg-bg/50">
              {usable.map((inv) => (
                <li key={inv.code} className="flex flex-wrap items-center gap-2 px-3 py-2">
                  <div className="min-w-24 flex-1">
                    <code className="font-mono text-sm font-semibold text-ink">{inv.code}</code>
                    <div className="truncate text-xs text-subtle">
                      {[inv.label, `expires ${formatExpiresIn(inv.expires_at)}`]
                        .filter(Boolean)
                        .join(" · ")}
                    </div>
                  </div>
                  <CopyButton text={inv.code} />
                  <button
                    type="button"
                    onClick={() => void act(() => api.deleteCoAdminInvite(inv.code))}
                    className={dangerButton}
                  >
                    Revoke
                  </button>
                </li>
              ))}
            </ul>
          ) : null}
          {used.length > 0 ? (
            <p className="text-xs text-subtle">
              Used:{" "}
              {used
                .map((inv) => `${inv.label || inv.code} (${formatRelativeTime(inv.redeemed_at!)})`)
                .join(", ")}
            </p>
          ) : null}
        </div>

        {isOwner ? (
          <div className="flex flex-wrap items-center justify-between gap-3 border-t border-border/70 pt-5">
            <p className="text-xs text-subtle">
              Deleting the arcade also deletes its cabs and players.
            </p>
            <button
              type="button"
              disabled={deleting}
              onClick={() => void deleteArcade()}
              className={dangerButton}
            >
              {deleting ? "Deleting…" : "Delete arcade"}
            </button>
          </div>
        ) : null}
      </div>
    </CollapsibleCard>
  );
}
