import { type QueryClient, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowLeft, KeyRound, Plus } from "lucide-react";
import { useState, type FormEvent } from "react";
import { Link, useSearchParams } from "react-router";

import {
  ApiError,
  createCredential,
  deleteCredential,
  listCredentials,
  replaceCredentialSecret,
  updateCredential,
} from "@/api/client";
import { CredentialSettingsFields, ExpiryBadge } from "@/components/CredentialSettings";
import { EmptyState } from "@/components/EmptyState";
import { ErrorState } from "@/components/ErrorState";
import { Button } from "@/components/ui/button";
import { Dialog, DialogActions } from "@/components/ui/dialog";
import { Field, inputClass } from "@/components/ui/field";
import { useToast } from "@/hooks/toast";
import {
  changedSettings,
  dateError,
  NO_SETTINGS,
  settingsFields,
  settingsOf,
  warnDaysOf,
} from "@/lib/expiry";
import { fieldErrors, problemText, unplaced } from "@/lib/problems";
import { CREDENTIAL_KINDS, credentialLabel } from "@/lib/watchKinds";
import { cn } from "@/lib/utils";
import type { Credential, CredentialKind } from "@/types/api";

// How often the counts refresh while a watch still has to run.
const PENDING_POLL_MS = 5_000;

const watchCount = (n: number) => (n === 1 ? "1 watch" : `${n} watches`);

/** Puts a stored credential's answer in every cached list. */
async function cacheCredential(client: QueryClient, c: Credential) {
  // A refresh sent before the change would bring back the old row, and "0 waiting" while no watch ran yet.
  await client.cancelQueries({ queryKey: ["credentials"] });
  client.setQueriesData<Credential[]>({ queryKey: ["credentials"] }, (list) =>
    list?.map((x) => (x.id === c.id ? c : x)),
  );
}

const SKELETON_WIDTHS = ["w-28", "w-24", "w-16", "w-14", "w-20", "w-20", "w-24"];

export function CredentialsPage() {
  const query = useQuery({
    queryKey: ["credentials", "all"],
    queryFn: () => listCredentials(),
    refetchInterval: (q) =>
      q.state.data?.some((c) => c.pending_count > 0) ? PENDING_POLL_MS : false,
  });
  const [creating, setCreating] = useState(false);

  return (
    <div className="mx-auto flex w-full max-w-5xl flex-col gap-6 px-5 py-8 md:px-10 md:py-12">
      <title>Credentials – gedour</title>
      <Link
        to="/settings"
        className="inline-flex w-fit items-center gap-1.5 text-sm text-muted hover:text-ink"
      >
        <ArrowLeft aria-hidden className="size-4" />
        Settings
      </Link>
      <div className="flex flex-wrap items-end justify-between gap-4">
        <div className="flex flex-col gap-2">
          <h1 className="font-display text-3xl font-semibold tracking-tight">Credentials</h1>
          <p className="max-w-prose text-muted">
            Tokens and registry logins your watches use for private targets or higher rate limits.
            Stored encrypted; a secret is never shown again after you save it.
          </p>
        </div>
        <Button variant="primary" onClick={() => setCreating(true)}>
          <Plus aria-hidden />
          Add credential
        </Button>
      </div>

      {query.isError && !query.data ? (
        <ErrorState
          title="Credentials could not be loaded."
          error={query.error}
          onRetry={() => void query.refetch()}
        />
      ) : !query.isPending && query.data.length === 0 ? (
        <EmptyState
          title="No credentials yet"
          body="Public repositories and images need none. Add a token when a watch targets something private."
        />
      ) : (
        <CredentialTable items={query.data ?? []} loading={query.isPending} />
      )}
      <CreateDialog open={creating} onClose={() => setCreating(false)} />
    </div>
  );
}

function CredentialTable({ items, loading }: { items: Credential[]; loading: boolean }) {
  // In the URL, so a failing watch's page links straight to the dialog.
  const [params, setParams] = useSearchParams();
  const setReplacing = (id: string | null) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (id) next.set("replace", id);
        else next.delete("replace");
        return next;
      },
      { replace: true },
    );
  const [editing, setEditing] = useState<Credential | null>(null);
  const [deleting, setDeleting] = useState<Credential | null>(null);
  return (
    <div className="relative overflow-x-auto rounded-xl border border-line bg-surface">
      <table className="w-full min-w-[760px] text-left text-sm" aria-busy={loading}>
        <caption className="sr-only">Credentials</caption>
        <thead className="border-b border-line text-xs tracking-wide text-muted uppercase">
          <tr>
            {["Name", "Kind", "Username", "Secret", "Expires", "Used by"].map((h) => (
              <th key={h} scope="col" className="px-4 py-3 font-medium">
                {h}
              </th>
            ))}
            <th scope="col" className="px-4 py-3">
              <span className="sr-only">Actions</span>
            </th>
          </tr>
        </thead>
        <tbody>
          {loading
            ? Array.from({ length: 3 }, (_, i) => (
                <tr
                  key={i}
                  data-testid="credential-skeleton"
                  className="border-b border-line last:border-0"
                >
                  {SKELETON_WIDTHS.map((w, j) => (
                    <td key={j} className="px-4 py-3.5">
                      <span
                        aria-hidden
                        className={cn("block h-3.5 animate-pulse rounded bg-line", w)}
                      />
                    </td>
                  ))}
                </tr>
              ))
            : items.map((c) => (
                <tr key={c.id} className="border-b border-line last:border-0">
                  <td className="px-4 py-3 font-medium">
                    <span className="inline-flex items-center gap-2">
                      <KeyRound aria-hidden className="size-3.5 text-muted" />
                      {c.name}
                    </span>
                    {c.note && (
                      <p className="mt-1 max-w-xs text-xs font-normal break-words whitespace-pre-line text-muted">
                        {c.note}
                      </p>
                    )}
                  </td>
                  <td className="px-4 py-3 text-muted">{credentialLabel(c.kind)}</td>
                  <td className="px-4 py-3">
                    {c.username ?? <span className="text-muted">—</span>}
                  </td>
                  <td
                    className="px-4 py-3 font-mono text-xs"
                    aria-label={c.last4 ? `ends in ${c.last4}` : "hidden"}
                  >
                    ••••{c.last4}
                  </td>
                  <td className="px-4 py-3">
                    <span className="flex flex-col gap-1">
                      {c.expires_on ? (
                        <span className="whitespace-nowrap">{c.expires_on}</span>
                      ) : (
                        <span className="text-muted">—</span>
                      )}
                      <ExpiryBadge credential={c} />
                    </span>
                  </td>
                  <td className="px-4 py-3 text-muted">
                    <span className="flex flex-col">
                      {watchCount(c.used_by_count)}
                      {c.failing_count > 0 && (
                        <span className="text-xs text-rose-700 dark:text-rose-300">
                          {c.failing_count} failing
                        </span>
                      )}
                      {c.pending_count > 0 && (
                        <span className="text-xs">{c.pending_count} waiting to run</span>
                      )}
                    </span>
                  </td>
                  <td className="px-4 py-2 text-right whitespace-nowrap">
                    <Button variant="ghost" size="sm" onClick={() => setReplacing(c.id)}>
                      Replace secret
                    </Button>
                    <Button variant="ghost" size="sm" onClick={() => setEditing(c)}>
                      Edit
                    </Button>
                    <Button variant="ghost" size="sm" onClick={() => setDeleting(c)}>
                      Delete
                    </Button>
                  </td>
                </tr>
              ))}
        </tbody>
      </table>
      {loading && <span className="sr-only">Loading credentials</span>}
      <ReplaceDialog
        credential={items.find((c) => c.id === params.get("replace")) ?? null}
        onClose={() => setReplacing(null)}
      />
      <Dialog
        open={editing !== null}
        title={`Edit ${editing?.name ?? ""}`}
        onClose={() => setEditing(null)}
      >
        {editing && <EditForm credential={editing} onClose={() => setEditing(null)} />}
      </Dialog>
      <DeleteDialog credential={deleting} onClose={() => setDeleting(null)} />
    </div>
  );
}

function UsernameField({
  value,
  onChange,
  error,
}: {
  value: string;
  onChange: (v: string) => void;
  error?: string;
}) {
  return (
    <Field label="Username" error={error}>
      {(p) => (
        <input
          {...p}
          autoComplete="off"
          value={value}
          onChange={(e) => onChange(e.target.value)}
          className={inputClass}
        />
      )}
    </Field>
  );
}

function SecretField({
  value,
  onChange,
  error,
  label = "Secret",
}: {
  value: string;
  onChange: (v: string) => void;
  error?: string;
  label?: string;
}) {
  return (
    <Field label={label} error={error} hint="Write-only: gedour never shows it again.">
      {(p) => (
        <input
          {...p}
          type="password"
          autoComplete="new-password"
          required
          minLength={8}
          value={value}
          onChange={(e) => onChange(e.target.value)}
          className={cn(inputClass, "font-mono")}
        />
      )}
    </Field>
  );
}

function CreateDialog({ open, onClose }: { open: boolean; onClose: () => void }) {
  const [name, setName] = useState("");
  const [kind, setKind] = useState<CredentialKind>("github_token");
  const [username, setUsername] = useState("");
  const [secret, setSecret] = useState("");
  const [settings, setSettings] = useState(NO_SETTINGS);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const client = useQueryClient();
  const toast = useToast();
  const close = () => {
    setSecret("");
    setErrors({});
    onClose();
  };
  const create = useMutation({
    mutationFn: () =>
      createCredential({
        name,
        kind,
        secret,
        username: kind === "registry_basic" ? username : undefined,
        expires_on: settings.expiresOn || undefined,
        expiry_warn_days: warnDaysOf(settings),
        note: settings.note || undefined,
      }),
    onSuccess: (c) => {
      void client.invalidateQueries({ queryKey: ["credentials"] });
      toast(`Saved ${c.name}`);
      setName("");
      setUsername("");
      setSettings(NO_SETTINGS);
      close();
    },
    onError: (err) => setErrors(fieldErrors(err)),
  });
  const submit = (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const bad = dateError(e.currentTarget);
    setErrors(bad ?? {});
    if (!bad) create.mutate();
  };
  return (
    <Dialog open={open} title="Add a credential" onClose={close}>
      <form noValidate onSubmit={submit} className="flex flex-col gap-4" aria-label="Credential">
        {unplaced(errors, [
          "name",
          "kind",
          "secret",
          ...settingsFields(settings),
          ...(kind === "registry_basic" ? ["username"] : []),
        ]).map((m) => (
          <p key={m} role="alert" className="text-sm text-rose-700 dark:text-rose-300">
            {m}
          </p>
        ))}
        <Field label="Name" error={errors.name}>
          {(p) => (
            <input
              {...p}
              value={name}
              maxLength={200}
              onChange={(e) => setName(e.target.value)}
              className={inputClass}
            />
          )}
        </Field>
        <Field label="Kind" error={errors.kind}>
          {(p) => (
            <select
              {...p}
              value={kind}
              onChange={(e) => setKind(e.target.value as CredentialKind)}
              className={inputClass}
            >
              {CREDENTIAL_KINDS.map((k) => (
                <option key={k.kind} value={k.kind}>
                  {k.label}
                </option>
              ))}
            </select>
          )}
        </Field>
        {kind === "registry_basic" && (
          <UsernameField value={username} onChange={setUsername} error={errors.username} />
        )}
        <SecretField
          label={kind === "registry_basic" ? "Password" : "Token"}
          value={secret}
          onChange={setSecret}
          error={errors.secret}
        />
        <CredentialSettingsFields value={settings} onChange={setSettings} errors={errors} />
        <DialogActions>
          <Button type="button" variant="ghost" onClick={close}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" disabled={create.isPending}>
            {create.isPending ? "Saving…" : "Save credential"}
          </Button>
        </DialogActions>
      </form>
    </Dialog>
  );
}

function ReplaceDialog({
  credential,
  onClose,
}: {
  credential: Credential | null;
  onClose: () => void;
}) {
  return (
    <Dialog
      open={credential !== null}
      title={`Replace the secret of ${credential?.name ?? ""}`}
      onClose={onClose}
    >
      {credential && <ReplaceForm credential={credential} onClose={onClose} />}
    </Dialog>
  );
}

// Mounted with the dialog: closing it forgets the secret.
function ReplaceForm({ credential, onClose }: { credential: Credential; onClose: () => void }) {
  const login = credential.kind === "registry_basic";
  const [username, setUsername] = useState(credential.username ?? "");
  const [secret, setSecret] = useState("");
  // The date starts empty: the stored one is the old secret's.
  const [initial] = useState(() => ({ ...settingsOf(credential), expiresOn: "" }));
  const [settings, setSettings] = useState(initial);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const client = useQueryClient();
  const toast = useToast();
  const replace = useMutation({
    mutationFn: () =>
      replaceCredentialSecret(credential.id, {
        secret,
        username: login ? username : undefined,
        ...changedSettings(initial, settings),
      }),
    onSuccess: async (c) => {
      await cacheCredential(client, c);
      void client.invalidateQueries({ queryKey: ["watches"] });
      void client.invalidateQueries({ queryKey: ["watch"] });
      toast(`Replaced the secret of ${c.name}`);
    },
    onError: (err) => setErrors(fieldErrors(err)),
  });
  return (
    <form
      noValidate
      aria-label="New secret"
      className="flex flex-col gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        const bad = dateError(e.currentTarget);
        setErrors(bad ?? {});
        // onClose here, not in the mutation: skipped once this form is gone, so a late answer never closes another dialog.
        if (!bad) replace.mutate(undefined, { onSuccess: onClose });
      }}
    >
      <p className="text-sm text-muted">
        Used by {watchCount(credential.used_by_count)}.
        {credential.used_by_count > 0 &&
          " Those not paused run at once with the new secret; nothing else changes on them."}
      </p>
      {unplaced(errors, [
        "secret",
        ...settingsFields(settings),
        ...(login ? ["username"] : []),
      ]).map((m) => (
        <p key={m} role="alert" className="text-sm text-rose-700 dark:text-rose-300">
          {m}
        </p>
      ))}
      {login && <UsernameField value={username} onChange={setUsername} error={errors.username} />}
      <SecretField
        label={login ? "New password" : "New token"}
        value={secret}
        onChange={setSecret}
        error={errors.secret}
      />
      <CredentialSettingsFields
        value={settings}
        onChange={setSettings}
        errors={errors}
        previousDate={credential.expires_on}
      />
      <DialogActions>
        <Button type="button" variant="ghost" onClick={onClose}>
          Cancel
        </Button>
        <Button type="submit" variant="primary" disabled={replace.isPending}>
          {replace.isPending ? "Replacing…" : "Replace secret"}
        </Button>
      </DialogActions>
    </form>
  );
}

function EditForm({ credential, onClose }: { credential: Credential; onClose: () => void }) {
  const [initial] = useState(() => settingsOf(credential));
  const [settings, setSettings] = useState(initial);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const client = useQueryClient();
  const toast = useToast();
  const save = useMutation({
    mutationFn: () => updateCredential(credential.id, changedSettings(initial, settings)),
    onSuccess: async (c) => {
      await cacheCredential(client, c);
      toast(`Saved ${c.name}`);
    },
    onError: (err) => setErrors(fieldErrors(err)),
  });
  return (
    <form
      noValidate
      aria-label="Credential settings"
      className="flex flex-col gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        const bad = dateError(e.currentTarget);
        setErrors(bad ?? {});
        if (!bad) save.mutate(undefined, { onSuccess: onClose });
      }}
    >
      {unplaced(errors, settingsFields(settings)).map((m) => (
        <p key={m} role="alert" className="text-sm text-rose-700 dark:text-rose-300">
          {m}
        </p>
      ))}
      <CredentialSettingsFields value={settings} onChange={setSettings} errors={errors} />
      <DialogActions>
        <Button type="button" variant="ghost" onClick={onClose}>
          Cancel
        </Button>
        <Button type="submit" variant="primary" disabled={save.isPending}>
          {save.isPending ? "Saving…" : "Save"}
        </Button>
      </DialogActions>
    </form>
  );
}

function DeleteDialog({
  credential,
  onClose,
}: {
  credential: Credential | null;
  onClose: () => void;
}) {
  const [inUse, setInUse] = useState<string[] | null>(null);
  const [error, setError] = useState("");
  const client = useQueryClient();
  const toast = useToast();
  const close = () => {
    setInUse(null);
    setError("");
    onClose();
  };
  const del = useMutation({
    mutationFn: () => deleteCredential(credential?.id ?? ""),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: ["credentials"] });
      toast(`Deleted ${credential?.name ?? "the credential"}`);
      close();
    },
    onError: (err) => {
      // 409: still attached to watches; name them so the user knows what to detach.
      if (err instanceof ApiError && err.status === 409) {
        setInUse(err.errors.map((e) => String(e.value)));
      } else setError(problemText(err));
    },
  });
  return (
    <Dialog open={credential !== null} title={`Delete ${credential?.name ?? ""}?`} onClose={close}>
      {inUse ? (
        <div role="alert" className="flex flex-col gap-2 text-sm">
          <p>This credential is still used by:</p>
          <ul className="list-disc pl-5 font-medium">
            {inUse.map((n) => (
              <li key={n}>{n}</li>
            ))}
          </ul>
          <p className="text-muted">
            Detach it from these watches (edit each one), then delete it.
          </p>
        </div>
      ) : (
        <p className="text-sm text-muted">
          The encrypted secret is erased. Watches cannot use it any more.
        </p>
      )}
      {error && (
        <p role="alert" className="text-sm text-rose-700 dark:text-rose-300">
          {error}
        </p>
      )}
      <DialogActions>
        <Button variant="ghost" onClick={close}>
          {inUse ? "Close" : "Cancel"}
        </Button>
        {!inUse && (
          <Button variant="danger" disabled={del.isPending} onClick={() => del.mutate()}>
            Delete
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}
