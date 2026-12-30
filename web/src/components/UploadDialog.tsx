import { type FormEvent, useId, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import {
  DEFAULT_VIDEO_DESCRIPTION,
  PRIVACY_OPTIONS,
  type VideoSettings,
  videoSettingsProblem,
} from "../lib/youtube";
import type { ClipItem, VideoPrivacy } from "../types";
import { Field, inputClass, Notice, plainButton, primaryButton } from "./admin/ui";

/** Lets a player check a clip's title, description and visibility before it goes to YouTube. Mount it to open it. */
export function UploadDialog({
  clip,
  onUpload,
  onClose,
}: {
  clip: ClipItem;
  /** Starts the upload. The dialog stays open and shows the error if it rejects. */
  onUpload: (settings: VideoSettings) => Promise<void>;
  onClose: () => void;
}) {
  const dialogRef = useRef<HTMLDialogElement | null>(null);
  const titleId = useId();
  const privacyHintId = useId();
  const [title, setTitle] = useState(clip.title);
  const [description, setDescription] = useState(DEFAULT_VIDEO_DESCRIPTION);
  const [privacy, setPrivacy] = useState<VideoPrivacy>("unlisted");
  const [starting, setStarting] = useState(false);
  const [error, setError] = useState("");

  useLayoutEffect(() => {
    const dialog = dialogRef.current;
    dialog?.showModal();
    // Close it while it is still on the page, so that the browser returns the focus.
    return () => dialog?.close();
  }, []);

  const submit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (starting) return;
    const settings = { title: title.trim(), description: description.trim(), privacy };
    const problem = videoSettingsProblem(settings);
    setError(problem);
    if (problem) return;
    setStarting(true);
    try {
      await onUpload(settings);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to start YouTube upload.");
      setStarting(false);
    }
  };

  // On <body>, so that it does not count as the last child of a `space-y-*` container.
  return createPortal(
    <dialog
      ref={dialogRef}
      aria-labelledby={titleId}
      // Closing it now would hide an error.
      onCancel={(e) => {
        if (starting) e.preventDefault();
      }}
      // React's development mode closes and reopens the dialog once.
      onClose={() => {
        if (!dialogRef.current?.open) onClose();
      }}
      className="confirm-dialog m-auto max-h-[calc(100dvh-2rem)] w-[calc(100%-2rem)] max-w-md overflow-y-auto rounded-lg border border-border-strong bg-surface p-0 text-ink shadow-float"
    >
      <form onSubmit={(e) => void submit(e)} className="space-y-4 p-5 sm:p-6">
        <h2 id={titleId} className="text-base font-semibold text-ink">
          Upload to YouTube
        </h2>

        <Field label="Title">
          <input
            type="text"
            required
            value={title}
            onChange={(e) => setTitle(e.target.value)}
            className={inputClass}
          />
        </Field>

        <Field label="Description (optional)">
          <textarea
            rows={3}
            value={description}
            onChange={(e) => setDescription(e.target.value)}
            className={`${inputClass} py-2.5`}
          />
        </Field>

        <div className="space-y-1.5">
          <Field label="Visibility">
            <select
              value={privacy}
              aria-describedby={privacyHintId}
              onChange={(e) => setPrivacy(e.target.value as VideoPrivacy)}
              className={inputClass}
            >
              {PRIVACY_OPTIONS.map((o) => (
                <option key={o.value} value={o.value}>
                  {o.label}
                </option>
              ))}
            </select>
          </Field>
          <p id={privacyHintId} className="text-xs text-subtle">
            {PRIVACY_OPTIONS.find((o) => o.value === privacy)?.hint}
          </p>
        </div>

        {error ? (
          <div role="alert">
            <Notice tone="err">{error}</Notice>
          </div>
        ) : null}

        <div className="flex flex-wrap justify-end gap-2.5 pt-1">
          <button type="button" disabled={starting} onClick={onClose} className={plainButton}>
            Cancel
          </button>
          <button type="submit" disabled={starting} className={primaryButton}>
            {starting ? "Starting…" : "Upload"}
          </button>
        </div>
      </form>
    </dialog>,
    document.body,
  );
}
