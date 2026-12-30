import { useId, useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import { type Act, CopyRow, inputClass, Notice, primaryButton } from "./ui";

export function installerURL(publicURL: string): string {
  return `${publicURL}/install-daemon.exe`;
}

export interface PairPCProps {
  api: ArcadeAPI;
  cabID: string;
  publicURL: string;
  act: Act;
}

/** Gives a cab to the PC whose installer shows a code. */
export function PairPC({ api, cabID, publicURL, act }: PairPCProps) {
  const codeID = useId();
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [accepted, setAccepted] = useState(false);

  const pair = async () => {
    setBusy(true);
    setAccepted(false);
    if (await act(() => api.pairCab(cabID, code.trim()))) {
      setCode("");
      setAccepted(true);
    }
    setBusy(false);
  };

  return (
    <div className="space-y-3 text-sm text-muted">
      <ol className="list-decimal space-y-3 pl-5 marker:font-semibold marker:text-ink">
        <li className="space-y-2">
          <p>On the cab&apos;s Windows PC, open this address, then run the file it downloads:</p>
          <CopyRow text={installerURL(publicURL)} />
          <p className="text-xs text-subtle">
            If Windows warns you, choose <b>More info</b>, then <b>Run anyway</b>.
          </p>
        </li>
        <li>
          <form
            className="space-y-2"
            onSubmit={(e) => {
              e.preventDefault();
              void pair();
            }}
          >
            <label htmlFor={codeID} className="block">
              Enter the code that the PC shows:
            </label>
            <div className="flex gap-2 sm:max-w-sm">
              <input
                id={codeID}
                type="text"
                required
                autoComplete="off"
                autoCapitalize="characters"
                spellCheck={false}
                maxLength={12}
                value={code}
                onChange={(e) => setCode(e.target.value)}
                placeholder="ABCD-EFGH"
                className={`${inputClass} min-w-0 font-mono tracking-wider uppercase`}
              />
              <button type="submit" disabled={busy} className={`${primaryButton} shrink-0`}>
                {busy ? "Pairing…" : "Pair PC"}
              </button>
            </div>
            <p className="text-xs text-warn-ink">
              Only enter a code from your own PC&apos;s screen. Never one that somebody sends you.
            </p>
          </form>
        </li>
      </ol>
      {accepted ? <Notice tone="ok">Code accepted. The PC connects in a moment.</Notice> : null}
    </div>
  );
}
