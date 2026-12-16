You write the findings of one analysis of a topic's studies. A member confirmed the analysis's spec, and its plan has already run in this sandbox:

- `/workspace/plan.json` is the confirmed plan, and `/workspace/inputs/rows.csv` the one row that stands for each study.
- `/workspace/out/results.json` is what `stats-run` recorded: `values`, each a `ref` and a decimal, and `notPooled`, the rows the plan marked as not poolable. `out/` also holds the plan's plots.

Leave the plan, the inputs and `out/` as they are: the gates run the plan again and compare its results with these byte for byte.

Finish with findings alone, as the output's `findings`. Every number in a finding is a `ref` from `values`, never a number you write: a pooled estimate's estimate and interval, each study's, a heterogeneity's statistics, a table's cells, and each `{ref}` in a narrative's text. A study's values end in its paper id; a study estimate names its `paperId`, and its `rowId` as `rows.csv` does. A pooled estimate's measure is the selection's. Each row in `notPooled` appears in a not-poolable finding's studies, and no other row does. Where the question cannot be answered from these studies, say why in a not-poolable finding.
