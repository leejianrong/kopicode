# The Aider-polyglot subset: how it was selected and what was verified

- **Card:** KOP-138 (generator: KAN-1406, [#153](https://github.com/leejianrong/kopicode/pull/153))
- **Corpus:** `bench/aider-go-python/`, 18 Go and 18 Python tasks, upstream
  `Aider-AI/polyglot-benchmark` @ `7e0611e77b54e2dea774cdc0aa00cf9f7ed6144f`
- **Design:** [`aider-polyglot-integration-scoping.md`](aider-polyglot-integration-scoping.md)

## The selection rule, as built

`tools/aidergen` walks each track's practice exercises in **alphabetical slug order**, drops
any whose oracle does not fail on the bare stub and pass on the reference solution (the
admission filter), and stops at `--limit 18`. So the subset is the **first 18 admitted
exercises per language, alphabetically**. That is why the Go list ends at
`palindrome-products` and the Python list at `pig-latin`.

**It is not stratified by category.** The scoping doc and KOP-138 asked for a stratified
subset; the generator never did that, and Aider's data carries no category field to
stratify on. What the rule does give: it is deterministic and reproducible, and the
admission filter is real. What it does not give: any control over difficulty or topic mix,
and nothing from the second half of the alphabet is represented. Nine slugs appear in
both languages (beer-song, book-store, bottle-song, bowling, connect, dominoes,
food-chain, forth, paasio), a side effect of the shared alphabetical prefix, which makes
Go/Python results partly paired.

Read any result on this subset as "18+18 alphabetically-first exercises", an external
anchor and not a sample of the 225. Choosing a stratified subset needs a stratum
definition (for example by exercise kind, or by upstream pass rate) and changes the
corpus digest; it is a separate decision and is not made here.

## Oracle verified in both directions

Run 2026-12-21 on go1.26.12 and Python 3.12.3:

```
go test -race -count=1 -tags integration -run Aider -v ./internal/corpus/
```

`TestAiderOracleFailsBeforeAndPassesAfter` asserts, for every task, that the oracle exits
non-zero on the starting tree and zero once `bench/_solutions/<id>/` is overlaid. All 36
subtests passed, so each task fails before and passes after:

| Language | Tasks | Fail before | Pass after |
|---|---|---|---|
| Go | 18 | 18 | 18 |
| Python | 18 | 18 | 18 |

The same test runs in CI under `make test-all`, so this is re-checked on every change,
not recorded once. Per-task detail is the subtest list above, named
`aider-{go,python}-<slug>`.

## Decision (2026-12-30, KOP-241)

The owner chose to **keep the alphabetical subset and label it**. The first published result (KOP-139) says "18 Go and 18 Python exercises, the alphabetically first admitted per language", is described as an external anchor and not a sample of the upstream set, and records the corpus digest. No re-stratification, so the digest does not change. If a result is later quoted as a headline, the follow-up is to run every admitted Go and Python exercise, which needs a generator change (a limit of none) and a fresh spend approval; its result would sit beside this one, not replace it.
