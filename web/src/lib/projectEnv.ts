import type { EnvLine, EnvVarLine, ProjectEnv, Site } from "../api/types";

/** Every variable line of the example file and the other example files, in order. */
export function exampleVars(pe: ProjectEnv | null): EnvVarLine[] {
  if (!pe) return [];
  const out: EnvVarLine[] = [];
  const add = (lines: EnvLine[]) => {
    for (const l of lines) if (l.kind === "variable") out.push(l);
  };
  add(pe.lines);
  for (const o of pe.others) add(o.lines);
  return out;
}

/** Names the project lists that the site has no value for: not supplied by NextServer and not hidden. */
export function missingSettings(site: Site): string[] {
  return exampleVars(site.projectEnv)
    .filter((l) => !l.set && !l.provided && !l.hidden)
    .map((l) => l.name);
}

/** The names that appear as a whole word in the lines (like the server's "asked" check). */
export function namesIn(names: string[], lines: string[]): string[] {
  const text = lines.join("\n");
  return names.filter((n) => n && new RegExp(`(^|[^A-Za-z0-9_])${n.replace(/[^A-Za-z0-9_]/g, "")}($|[^A-Za-z0-9_])`).test(text));
}

/** A line of the environment form after hiding. */
export type FormItem =
  /** A run of comment lines, one string per line. */
  | { kind: "comment"; key: string; lines: string[]; hidden: boolean }
  | { kind: "blank"; key: string }
  | { kind: "file"; key: string; file: string; hidden: boolean }
  | { kind: "variable"; key: string; line: EnvVarLine; hidden: boolean };

/**
 * Lays out the example file for the form. `isHidden` says whether a variable row is hidden.
 * A comment run whose variables (up to the next blank line) are all hidden is hidden too;
 * a comment run with no variables after it (a header or footer note) never is.
 * With `showHidden` every item stays, flagged; otherwise hidden items are left out.
 * Consecutive gaps collapse to one, and the form never starts or ends with a gap.
 */
export function layoutForm(pe: ProjectEnv, isHidden: (l: EnvVarLine) => boolean, showHidden: boolean): FormItem[] {
  const items: FormItem[] = [];
  const section = (lines: EnvLine[], prefix: string) => {
    const hiddenVar = lines.map((l) => l.kind === "variable" && isHidden(l));
    const out: FormItem[] = [];
    for (let i = 0; i < lines.length; i++) {
      const l = lines[i]!;
      const key = `${prefix}${i}`;
      if (l.kind === "blank") out.push({ kind: "blank", key });
      else if (l.kind === "variable") out.push({ kind: "variable", key, line: l, hidden: hiddenVar[i]! });
      else {
        // Start of a comment run: look at the variables under it, up to the next blank line.
        let vars = 0;
        let hidden = 0;
        for (let j = i; j < lines.length && lines[j]!.kind !== "blank"; j++) {
          if (lines[j]!.kind === "variable") {
            vars++;
            if (hiddenVar[j]) hidden++;
          }
        }
        const run: string[] = [];
        let j = i;
        for (; j < lines.length && lines[j]!.kind === "comment"; j++) run.push((lines[j] as { kind: "comment"; text: string }).text);
        out.push({ kind: "comment", key, lines: run, hidden: vars > 0 && hidden === vars });
        i = j - 1;
      }
    }
    return out;
  };
  items.push(...section(pe.lines, "l"));
  pe.others.forEach((o, n) => {
    const vars = section(o.lines, `o${n}-`);
    const allHidden = vars.every((v) => v.kind !== "variable" || v.hidden);
    items.push({ kind: "blank", key: `o${n}-gap` }, { kind: "file", key: `o${n}-file`, file: o.file, hidden: allHidden }, ...vars);
  });

  const shown = showHidden ? items : items.filter((it) => it.kind === "blank" || !it.hidden);
  const out: FormItem[] = [];
  for (const it of shown) {
    if (it.kind === "blank" && (out.length === 0 || out[out.length - 1]!.kind === "blank")) continue;
    out.push(it);
  }
  while (out.length && out[out.length - 1]!.kind === "blank") out.pop();
  return out;
}
