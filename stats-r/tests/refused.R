# R's stats-run refuses what the stats library's refuses, with the same exit code, naming
# what it refuses as the library's tests hold the library to.
#
# Rscript --vanilla refused.R <stats/fixtures>, in the image.

fixtures <- commandArgs(TRUE)[1]
bcg <- file.path(fixtures, "bcg")
fixture <- jsonlite::read_json(file.path(bcg, "plan.json"))
failures <- character()

stats_run <- function(args) {
  err <- tempfile()
  status <- system2("stats-run", args, stdout = FALSE, stderr = err)
  list(status = status, err = paste(readLines(err, warn = FALSE), collapse = "\n"))
}

expect <- function(args, status, message = "") {
  got <- stats_run(args)
  if (got$status != status || !grepl(message, got$err, fixed = TRUE)) {
    failures <<- c(failures, sprintf("stats-run %s: exit %d, %s; want exit %d naming %s", paste(args, collapse = " "), got$status, got$err, status, message))
  }
}

write_plan <- function(p) {
  path <- tempfile(fileext = ".json")
  jsonlite::write_json(p, path, auto_unbox = TRUE)
  path
}

with_param <- function(p, i, name, value) {
  j <- which(vapply(p[[i]]$params, function(x) x$name, "") == name)
  p[[i]]$params[[j]]$value <- value
  p
}

edit <- function(p, i, ...) {
  fields <- list(...)
  for (k in names(fields)) p[[i]][[k]] <- fields[[k]]
  p
}

all_rows <- function(s) {
  s$params <- s$params[1:2]
  s
}

refusals <- list(
  list(function(p) edit(p, 1, version = 1), "plan[0]: unknown field 'version'"),
  list(function(p) edit(p, 2, call = "meta_regression"), "step 's2': unknown call 'meta_regression'"),
  list(function(p) {
    p[[2]]$call <- NULL
    p
  }, "step 's2'.call: want a non-empty string, got null"),
  list(function(p) edit(p, 2, params = c(p[[2]]$params, list(list(name = "weights", value = "equal")))), "step 's2': unknown param 'weights' for pool"),
  list(function(p) edit(p, 2, params = c(p[[2]]$params, list(list(name = "method", value = "fixed_effect")))), "step 's2': param 'method' repeats"),
  list(function(p) {
    p[[2]]$params[[1]]$kind <- "x"
    p
  }, "step 's2'.params[0]: unknown field 'kind'"),
  list(function(p) edit(p, 1, params = p[[1]]$params[1]), "step 's1': missing param 'measure' for effect_sizes"),
  list(function(p) with_param(p, 1, "measure", "hazard_ratio"), "step 's1': param 'measure': 'hazard_ratio': want one of odds_ratio, risk_ratio"),
  list(function(p) with_param(p, 1, "measure", ""), "step 's1': param 'measure': '': want one of"),
  list(function(p) with_param(p, 1, "measure", 2), "step 's1': param 'measure': want a string, got 2"),
  list(function(p) with_param(p, 2, "method", "RandomEffects"), "param 'method': 'RandomEffects': want one of fixed_effect, random_effects"),
  list(function(p) edit(p, 2, step = "s1"), "plan[1].step: 's1' repeats an earlier step's key"),
  list(function(p) edit(p, 2, step = "s/2"), "is not a key of the form"),
  list(function(p) with_param(p, 2, "effect_sizes", "s9"), "step 's2': param 'effect_sizes': 's9' is no earlier effect_sizes step"),
  list(function(p) with_param(p, 5, "pool", "s1"), "step 's5': param 'pool': 's1' is no earlier pool step"),
  list(function(p) with_param(p, 1, "input", "../secrets.csv"), "param 'input': '../secrets.csv': want a value of the form"),
  list(function(p) with_param(p, 6, "file", "results.json"), "param 'file': 'results.json': want a value of the form"),
  list(function(p) with_param(p, 11, "file", "bcg-rr.svg"), "file 'bcg-rr.svg' is written by an earlier step"),
  list(function(p) edit(p, 2, params = c(p[[2]]$params, list(list(name = "tau_squared", value = "reml")))), "param 'tau_squared' is for random_effects alone"),
  list(function(p) with_param(p, 8, "effect_sizes", "s1"), "step 's8': comes after a pool over 's1'"),
  list(function(p) append(p, list(edit(p, 8, step = "s8b")[[8]]), after = 8), "step 's8b': marks a row of 's7' that 's8' marks"),
  list(function(p) append(p, list(all_rows(edit(p, 8, step = "s8b")[[8]])), after = 8), "step 's8b': marks a row of 's7' that 's8' marks"),
  list(function(p) append(p, list(all_rows(edit(p, 8, step = "s8a")[[8]])), after = 7), "step 's8': marks a row of 's7' that 's8a' marks"),
  list(function(p) {
    p[[8]] <- all_rows(p[[8]])
    append(p, list(edit(p, 8, step = "s8b")[[8]]), after = 8)
  }, "step 's8b': marks a row of 's7' that 's8' marks"),
  list(function(p) {
    p[[8]] <- all_rows(p[[8]])
    p
  }, "step 's9': pools 's7', every row of which 's8' marks"),
  list(function(p) with_param(p, 8, "reason", "Declined"), "param 'reason': 'Declined': want one of"),
  list(function(p) edit(p, 3, params = rev(p[[3]]$params)), "step 's3': params out of order; pool takes effect_sizes, method, tau_squared"),
  list(function(p) list(), "plan: want a non-empty list of steps")
)
for (r in refusals) expect(c("--check", write_plan(r[[1]](fixture))), 1, r[[2]])

# Marks that do not overlap are accepted.
accepted <- list(
  append(fixture, list(edit(fixture, 8, step = "s8b", params = c(fixture[[8]]$params[1:2], list(list(name = "row", value = "bcg-09"))))[[8]]), after = 8),
  append(fixture, list(edit(fixture, 8, step = "s1b", params = c(list(list(name = "effect_sizes", value = "s1")), fixture[[8]]$params[2:3]))[[8]]), after = 1),
  c(fixture, list(edit(fixture, 7, step = "s12")[[7]], edit(fixture, 8, step = "s13", params = list(list(name = "effect_sizes", value = "s12"), fixture[[8]]$params[[2]]))[[8]]))
)
for (p in accepted) expect(c("--check", write_plan(p)), 0)

bytes_plan <- function(bytes) {
  path <- tempfile(fileext = ".json")
  writeBin(bytes, path)
  path
}
expect(c("--check", bytes_plan(charToRaw('[{"step": "s1", "step": "s2", "call": "heterogeneity"}]'))), 1, "key 'step' repeats")
expect(c("--check", bytes_plan(charToRaw("["))), 1, "not JSON")
expect(c("--check", bytes_plan(as.raw(c(0xef, 0xbb, 0xbf, 0x5b, 0xff, 0x5d)))), 1, "is not UTF-8 at byte 4")

# An input row the run cannot use fails the run, naming its line.
with_rows <- function(text, bytes = charToRaw(text)) {
  inputs <- tempfile()
  dir.create(inputs)
  csv <- file.path(inputs, "bcg.csv")
  writeBin(c(readBin(file.path(bcg, "inputs", "bcg.csv"), "raw", 1e6), bytes), csv)
  inputs
}
run_with <- function(inputs, status, message, plan = file.path(bcg, "plan.json")) expect(c(plan, inputs, tempfile()), status, message)
long <- strrep("x", 131073)
rows <- list(
  c("extra,extra-1999,4.5,10,1,10\n", "line 15 column 'treatment_events': '4.5' is not a count"),
  c("bcg-01,again-1999,1,10,1,10\n", "line 15: row id 'bcg-01' repeats"),
  c(",empty-1999,1,10,1,10\n", "line 15: no row id"),
  c("extra,,1,10,1,10\n", "line 15: paper id '' is not of the form"),
  c("extra,a/b,1,10,1,10\n", "line 15: paper id 'a/b' is not of the form"),
  c("extra,aronson-1948,1,10,1,10\n", "line 15: paper id 'aronson-1948' repeats"),
  c("extra,extra-1999,11,10,1,10\n", "events must lie between 0 and a positive total"),
  c("extra,extra-1999,1,10,1\n", "input bcg.csv line 15: fewer fields than the header's 6"),
  c("extra,extra-1999,1,10,1,10,7\n", "input bcg.csv line 15: more fields than the header's 6"),
  c("\"two\nlines\",extra-1999,1,10,1,10\nshort,extra-2000,1,10,1\n", "input bcg.csv line 17: fewer fields"),
  c(paste0("extra,", long, ",1,10,1,10\n"), "input bcg.csv line 15: "),
  c(paste0("\n\nextra,", long, ",1,10,1,10\n"), "input bcg.csv line 17: "),
  c("extra,\"x\"y,1,10,1,10\n", "input bcg.csv line 15: "),
  c("extra,\"open,1,10,1,10\n", "input bcg.csv line 15: unexpected end of data")
)
for (r in rows) run_with(with_rows(r[1]), 1, r[2])
run_with(with_rows(bytes = as.raw(c(charToRaw("extra,"), 0xff, charToRaw(",1,10,1,10\n")))), 1, "input bcg.csv: not UTF-8")
run_with(tempfile(), 1, "bcg.csv")
run_with(file.path(bcg, "inputs"), 1, "step 's8': row 'nobody' is not in 's7'", write_plan(with_param(fixture, 8, "row", "nobody")))

# A UTF-8 BOM in the plan or an input is read past.
bom <- as.raw(c(0xef, 0xbb, 0xbf))
inputs <- tempfile()
dir.create(inputs)
writeBin(c(bom, readBin(file.path(bcg, "inputs", "bcg.csv"), "raw", 1e6)), file.path(inputs, "bcg.csv"))
out <- tempfile()
expect(c(bytes_plan(c(bom, readBin(file.path(bcg, "plan.json"), "raw", 1e6))), inputs, out), 0)
if (!identical(jsonlite::read_json(file.path(out, "results.json"))$values, jsonlite::read_json(file.path(bcg, "results.json"))$values)) {
  failures <- c(failures, "a BOM changed the values")
}

# A row id with a slash runs and is marked.
inputs <- with_rows("")
csv <- file.path(inputs, "bcg.csv")
writeLines(sub("^bcg-08,", "result/bcg 08,", readLines(csv)), csv)
out <- tempfile()
expect(c(write_plan(with_param(fixture, 8, "row", "result/bcg 08")), inputs, out), 0)
if (!identical(jsonlite::read_json(file.path(out, "results.json"))$notPooled[[1]]$rowId, "result/bcg 08")) failures <- c(failures, "the slashed row id was not marked")

# The output directory must be empty; usage is exit 2.
expect(c(file.path(bcg, "plan.json"), file.path(bcg, "inputs"), out), 1, "not empty")
expect(character(), 2, "usage: stats-run")
expect("--check", 2, "usage: stats-run")
expect(c("--calls", "x"), 2, "usage: stats-run")

if (length(failures)) stop(paste(c("", failures), collapse = "\n"))
cat("refusals ok\n")
