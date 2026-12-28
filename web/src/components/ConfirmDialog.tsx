import { type FormEvent, useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";

export interface ConfirmDialogOptions {
  title: string;
  message: string;
  confirmLabel?: string;
  cancelLabel?: string;
  tone?: "danger" | "warn";
}

interface ConfirmDialogProps {
  options: ConfirmDialogOptions | null;
  onResult: (confirmed: boolean) => void;
}

export function ConfirmDialog({ options, onResult }: ConfirmDialogProps) {
  const dialogRef = useRef<HTMLDialogElement | null>(null);
  const cancelBtnRef = useRef<HTMLButtonElement | null>(null);
  const mountedRef = useRef(false);
  const settledRef = useRef(true);
  const onResultRef = useRef(onResult);
  const titleId = useId();
  const descId = useId();

  useLayoutEffect(() => {
    onResultRef.current = onResult;
  });

  useLayoutEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;

    if (options) {
      settledRef.current = false;
      dialog.returnValue = "";
      if (!dialog.open) {
        dialog.showModal();
      }
      // Explicitly focus the safe Cancel action on every open (React does not re-run autoFocus on reused elements).
      cancelBtnRef.current?.focus();
    } else if (dialog.open) {
      settledRef.current = true;
      dialog.close("");
    }
  }, [options]);

  useLayoutEffect(() => {
    mountedRef.current = true;
    const dialog = dialogRef.current;
    return () => {
      mountedRef.current = false;
      const wasOpen = Boolean(dialog?.open);
      if (dialog?.open) {
        // Close while still in the DOM so the browser returns focus to the trigger element.
        dialog.close("");
      }
      if (wasOpen) {
        // Defer so React StrictMode's synchronous remount is ignored, while a real unmount (e.g. an
        // owner switching to an early-return branch) still cancels the pending confirmation.
        queueMicrotask(() => {
          if (!mountedRef.current && !settledRef.current) {
            settledRef.current = true;
            onResultRef.current(false);
          }
        });
      }
    };
  }, []);

  const handleSubmit = (e: FormEvent<HTMLFormElement>) => {
    // Settle on submit (deferred past native <form method="dialog"> close) because browsers queue
    // the dialog `close` event asynchronously after the dialog is already closed and the page is
    // interactive again.
    const submitter = (e.nativeEvent as SubmitEvent).submitter as HTMLButtonElement | null;
    const confirmed = submitter?.value === "confirm";
    settledRef.current = true;
    queueMicrotask(() => {
      onResultRef.current(confirmed);
    });
  };

  const handleClose = () => {
    const dialog = dialogRef.current;
    // Ignore close events queued by React StrictMode's simulated unmount or an earlier prompt
    // after a new prompt has already reopened the dialog.
    if (dialog?.open) return;
    const confirmed = dialog?.returnValue === "confirm";
    if (dialog) {
      dialog.returnValue = "";
    }
    if (settledRef.current) return;
    settledRef.current = true;
    onResultRef.current(confirmed);
  };

  const isWarn = options?.tone === "warn";
  const borderClass = isWarn ? "border-warn/45" : "border-danger/45";
  const confirmBtnClass = isWarn
    ? "bg-amber-400 text-slate-950 hover:bg-amber-300"
    : "bg-red-700 text-white hover:bg-red-600";

  return (
    <dialog
      ref={dialogRef}
      aria-labelledby={titleId}
      aria-describedby={descId}
      onClose={handleClose}
      className={`confirm-dialog m-auto w-[calc(100%-2rem)] max-w-md rounded-2xl border ${borderClass} bg-surface p-0 text-ink shadow-2xl shadow-black/60`}
    >
      {options ? (
        <form method="dialog" onSubmit={handleSubmit} className="space-y-4 p-5 sm:p-6">
          <div className="space-y-2">
            <h1 id={titleId} className="text-base font-semibold tracking-tight break-words text-ink">
              {options.title}
            </h1>
            <p id={descId} className="text-sm leading-relaxed break-words whitespace-pre-line text-muted">
              {options.message}
            </p>
          </div>

          <div className="flex flex-wrap justify-end gap-2.5 pt-1">
            <button
              ref={cancelBtnRef}
              type="submit"
              value="cancel"
              className="inline-flex min-h-11 items-center justify-center rounded-xl border border-border-strong bg-elevated px-4 text-xs font-semibold text-ink transition hover:bg-border focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-indigo-300"
            >
              {options.cancelLabel || "Cancel"}
            </button>
            <button
              type="submit"
              value="confirm"
              className={`inline-flex min-h-11 items-center justify-center rounded-xl px-4 text-xs font-semibold shadow-sm transition focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-indigo-300 ${confirmBtnClass}`}
            >
              {options.confirmLabel || "Confirm"}
            </button>
          </div>
        </form>
      ) : null}
    </dialog>
  );
}

export function useConfirmDialog() {
  const [options, setOptions] = useState<ConfirmDialogOptions | null>(null);
  const resolveRef = useRef<((confirmed: boolean) => void) | null>(null);

  useEffect(() => {
    return () => {
      resolveRef.current?.(false);
      resolveRef.current = null;
    };
  }, []);

  const confirm = useCallback((nextOptions: ConfirmDialogOptions): Promise<boolean> => {
    if (resolveRef.current) {
      resolveRef.current(false);
      resolveRef.current = null;
    }
    return new Promise<boolean>((resolve) => {
      resolveRef.current = resolve;
      setOptions(nextOptions);
    });
  }, []);

  const handleResult = useCallback((confirmed: boolean) => {
    const resolve = resolveRef.current;
    resolveRef.current = null;
    setOptions(null);
    resolve?.(confirmed);
  }, []);

  return {
    confirm,
    // Portal to <body> so the hidden <dialog> never becomes the last child of a `space-y-*` container, which would
    // give the real last child an unwanted bottom margin.
    dialog: createPortal(<ConfirmDialog options={options} onResult={handleResult} />, document.body),
  };
}
