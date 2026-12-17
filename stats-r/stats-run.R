# `stats-run`, as the stats library's: runs a plan over its inputs into results.json and the
# plan's plots, checks a plan alone, or prints the calls a plan may make. It exits 0 on
# success, 1 when the run or plan is refused or fails, 2 on usage.
#
# An input is a CSV with the columns COLUMNS: one row per study, keyed by its row id, which
# a plan's `row` names, and by its paper id, which a study's values are recorded under, with
# each arm's events and total. Effects are metafor's escalc, pools its rma.uni.
#
# The run writes only into the output directory, which it creates or which must be empty,
# and only once every output is within MAX_FILE_BYTES; one over it fails the run, naming it.

here <- dirname(sub("^--file=", "", grep("^--file=", commandArgs(FALSE), value = TRUE)))
for (f in c("plan.R", "results.R", "forest.R")) source(file.path(here, f))

USAGE <- "usage: stats-run <plan.json> <inputs-dir> <out-dir> | stats-run --check <plan.json> | stats-run --calls"
MAX_FILE_BYTES <- 2^20
RESULTS_FILE <- "results.json"
COLUMNS <- c("row_id", "paper_id", "treatment_events", "treatment_total", "control_events", "control_total")
# Python's csv.field_size_limit().
FIELD_LIMIT <- 131072
Z <- qnorm(0.975)

MEASURES <- list(odds_ratio = list(escalc = "OR", label = "Odds ratio"), risk_ratio = list(escalc = "RR", label = "Risk ratio"))
# By method, and a random-effects pool's by its estimator.
METHODS <- list(
  fixed_effect = list(rma = "EE", label = "Fixed effect"),
  reml = list(rma = "REML", label = "Random effects (REML)"),
  dersimonian_laird = list(rma = "DL", label = "Random effects (DerSimonian-Laird)")
)
# REML's Fisher scoring starts from the DerSimonian-Laird value, stops once τ² moves less
# than this, and fails past the iteration cap, as the stats library's does.
REML_TOLERANCE <- 1e-10
REML_MAX_ITERATIONS <- 100

main <- function(args) {
  if (identical(args, "--calls")) {
    return(function() cat(readChar(CALLS_FILE, file.size(CALLS_FILE), useBytes = TRUE)))
  }
  if (length(args) == 2 && args[1] == "--check") return(function() load_plan(args[2]))
  if (length(args) == 3 && !startsWith(args[1], "--")) return(function() run(args[1], args[2], args[3]))
  NULL
}

run <- function(plan_path, inputs_dir, out_dir) {
  steps <- load_plan(plan_path)
  if (file.exists(out_dir) && length(list.files(out_dir, all.files = TRUE, no.. = TRUE))) refuse("output directory %s is not empty", out_dir)
  if (file.exists(out_dir) && !dir.exists(out_dir)) refuse("%s: Not a directory", out_dir)
  suppressPackageStartupMessages(library(metafor))
  r <- new.env()
  r$inputs_dir <- inputs_dir
  r$values <- list()
  r$not_pooled <- list()
  r$plots <- list()
  r$tables <- list()
  r$marked <- list()
  r$pools <- list()
  for (s in steps) STEPS[[s$call]](r, s)
  outputs <- r$plots
  outputs[[RESULTS_FILE]] <- encode(r$values, r$not_pooled)
  names <- sort(names(outputs), method = "radix")
  for (name in names) {
    size <- length(outputs[[name]])
    if (size > MAX_FILE_BYTES) refuse("%s is %d bytes, over the %d-byte limit", name, size, MAX_FILE_BYTES)
  }
  dir.create(out_dir, recursive = TRUE, showWarnings = FALSE)
  for (name in names) writeBin(outputs[[name]], file.path(out_dir, name))
}

record <- function(r, step, name, value, paper = "") {
  r$values[[if (nzchar(paper)) paste(step, name, paper, sep = "/") else paste(step, name, sep = "/")]] <- decimal(value)
}

STEPS <- list(
  effect_sizes = function(r, s) {
    measure <- s$params[["measure"]]
    rows <- read_input(r$inputs_dir, s$params[["input"]])
    es <- suppressWarnings(escalc(measure = MEASURES[[measure]]$escalc, ai = rows$e1, bi = rows$n1 - rows$e1, ci = rows$e2, di = rows$n2 - rows$e2))
    rows$effect <- as.vector(es$yi)
    rows$variance <- as.vector(es$vi)
    for (i in seq_len(nrow(rows))) {
      effect <- rows$effect[i]
      variance <- rows$variance[i]
      if (!(is.finite(effect) && is.finite(variance) && variance > 0)) {
        refuse("step %s: row %s: an effect of %s with variance %s is no finite effect with a positive variance", q(s$step), q(rows$row_id[i]), effect, variance)
      }
      half <- Z * sqrt(variance)
      paper <- rows$paper_id[i]
      record(r, s$step, "estimate", exp(effect), paper)
      record(r, s$step, "ci95_lower", exp(effect - half), paper)
      record(r, s$step, "ci95_upper", exp(effect + half), paper)
      record(r, s$step, "log_estimate", effect, paper)
      record(r, s$step, "log_variance", variance, paper)
    }
    record(r, s$step, "rows", nrow(rows))
    record(r, s$step, "zero_cells_repaired", sum(rows$e1 == 0 | rows$e1 == rows$n1 | rows$e2 == 0 | rows$e2 == rows$n2))
    r$tables[[s$step]] <- list(measure = measure, rows = rows)
  },
  not_poolable = function(r, s) {
    source <- s$params[["effect_sizes"]]
    rows <- r$tables[[source]]$rows
    row <- s$params[["row"]]
    if (nzchar(row) && !row %in% rows$row_id) refuse("step %s: row %s is not in %s", q(s$step), q(row), q(source))
    ids <- if (nzchar(row)) row else rows$row_id
    r$marked[[source]] <- c(r$marked[[source]], ids)
    for (id in ids) {
      paper <- rows$paper_id[rows$row_id == id]
      r$not_pooled[[length(r$not_pooled) + 1]] <- list(step = s$step, rowId = id, paperId = paper, reason = reason_name(s$params[["reason"]]))
    }
    record(r, s$step, "rows", length(ids))
  },
  pool = function(r, s) {
    source <- s$params[["effect_sizes"]]
    table <- r$tables[[source]]
    rows <- table$rows
    included <- !rows$row_id %in% r$marked[[source]]
    method <- s$params[["method"]]
    m <- METHODS[[if (method == "fixed_effect") method else s$params[["tau_squared"]]]]
    if (sum(included) < 2) refuse("step %s: pooling needs at least 2 studies, got %d", q(s$step), sum(included))
    yi <- rows$effect[included]
    vi <- rows$variance[included]
    control <- list()
    if (m$rma == "REML") {
      control <- list(tau2.init = rma.uni(yi, vi, method = "DL")$tau2, threshold = REML_TOLERANCE, maxiter = REML_MAX_ITERATIONS)
    }
    fit <- tryCatch(rma.uni(yi, vi, method = m$rma, control = control), error = function(e) refuse("step %s: %s", q(s$step), conditionMessage(e)))
    weights <- as.vector(weights(fit))
    r$pools[[s$step]] <- list(measure = table$measure, rows = rows, included = included, weights = weights, fit = fit, label = m$label)
    estimate <- as.vector(fit$beta)
    record(r, s$step, "estimate", exp(estimate))
    record(r, s$step, "ci95_lower", exp(fit$ci.lb))
    record(r, s$step, "ci95_upper", exp(fit$ci.ub))
    record(r, s$step, "log_estimate", estimate)
    record(r, s$step, "standard_error", fit$se)
    record(r, s$step, "z", fit$zval)
    record(r, s$step, "p_value", fit$pval)
    record(r, s$step, "studies", sum(included))
    record(r, s$step, "not_pooled", sum(!included))
    papers <- rows$paper_id[included]
    for (i in seq_along(papers)) record(r, s$step, "weight", weights[i], papers[i])
  },
  heterogeneity = function(r, s) {
    fit <- r$pools[[s$params[["pool"]]]]$fit
    record(r, s$step, "q", fit$QE)
    record(r, s$step, "df", as.integer(fit$k - fit$p))
    record(r, s$step, "p_value", fit$QEp)
    record(r, s$step, "tau_squared", fit$tau2)
    # metafor's fixed-effect I² divides by Q; with Q 0, every I² is 0.
    record(r, s$step, "i_squared", if (fit$QE == 0) 0 else fit$I2)
    record(r, s$step, "h_squared", fit$H2)
  },
  forest_plot = function(r, s) {
    p <- r$pools[[s$params[["pool"]]]]
    weight <- rep(NA_real_, nrow(p$rows))
    weight[p$included] <- p$weights
    rows <- data.frame(study = p$rows$paper_id, effect = p$rows$effect, variance = p$rows$variance, weight = weight)
    fit <- p$fit
    pooled <- list(estimate = as.vector(fit$beta), ci_lower = fit$ci.lb, ci_upper = fit$ci.ub)
    r$plots[[s$params[["file"]]]] <- render(rows, pooled, MEASURES[[p$measure]]$label, p$label)
  }
)

# The input's rows: row_id, paper_id and each arm's events and total, e1, n1, e2 and n2.
read_input <- function(inputs_dir, name) {
  path <- file.path(inputs_dir, name)
  if (!file.exists(path)) refuse("input %s: No such file or directory", name)
  if (dir.exists(path)) refuse("input %s: Is a directory", name)
  text <- utf8_text(readBin(path, "raw", file.size(path)), function(why) refuse("input %s: %s", name, why))
  records <- read_csv(text, function(line, why) refuse("input %s line %d: %s", name, line, why))
  header <- if (length(records)) records[[1]]$fields else character()
  for (column in COLUMNS) {
    if (!column %in% header) refuse("input %s: no column %s", name, q(column))
  }
  records <- Filter(function(r) length(r$fields) > 0, records[-1])
  if (!length(records)) refuse("input %s: no rows", name)
  # A column named twice is read from its last.
  at <- vapply(COLUMNS, function(c) max(which(header == c)), 0)
  out <- data.frame(row_id = character(), paper_id = character(), e1 = numeric(), n1 = numeric(), e2 = numeric(), n2 = numeric())
  for (r in records) {
    where <- sprintf("input %s line %d", name, r$line)
    if (length(r$fields) != length(header)) {
      refuse("%s: %s fields than the header's %d", where, if (length(r$fields) > length(header)) "more" else "fewer", length(header))
    }
    row <- as.list(setNames(r$fields[at], COLUMNS))
    if (!nzchar(row$row_id)) refuse("%s: no row id", where)
    if (row$row_id %in% out$row_id) refuse("%s: row id %s repeats", where, q(row$row_id))
    if (!full_match(PAPER, row$paper_id)) refuse("%s: paper id %s is not of the form %s", where, q(row$paper_id), "[^/\\s]+")
    if (row$paper_id %in% out$paper_id) refuse("%s: paper id %s repeats; a study is one paper's row", where, q(row$paper_id))
    counts <- vapply(COLUMNS[3:6], function(c) {
      if (!grepl("\\A[0-9]+\\z", row[[c]], perl = TRUE)) refuse("%s column %s: %s is not a count", where, q(c), q(row[[c]]))
      as.numeric(row[[c]])
    }, 0)
    if (!(counts[1] <= counts[2] && counts[3] <= counts[4] && counts[2] > 0 && counts[4] > 0)) {
      refuse("%s: events must lie between 0 and a positive total", where)
    }
    out[nrow(out) + 1, ] <- list(row$row_id, row$paper_id, counts[1], counts[2], counts[3], counts[4])
  }
  out
}

# text's records as Python's csv reader reads them with strict quoting: each its fields and
# the line it ends on, a blank line a record of no fields. why(line, message) refuses.
read_csv <- function(text, why) {
  tokens <- regmatches(text, gregexpr("\r\n|[\r\n\",]|[^\r\n\",]+", text, perl = TRUE))[[1]]
  records <- list()
  fields <- character()
  field <- ""
  state <- "record"
  line <- 1
  add <- function(s) {
    field <<- paste0(field, s)
    if (nchar(field) > FIELD_LIMIT) why(line, sprintf("field larger than field limit (%d)", FIELD_LIMIT))
  }
  save <- function() {
    fields <<- c(fields, field)
    field <<- ""
  }
  end <- function() {
    records[[length(records) + 1]] <<- list(fields = fields, line = line)
    fields <<- character()
  }
  for (t in tokens) {
    newline <- t %in% c("\r\n", "\r", "\n")
    if (state == "quoted") {
      if (t == "\"") state <- "quote" else add(t)
    } else if (newline) {
      if (state != "record") save()
      state <- "crnl"
    } else if (t == ",") {
      save()
      state <- "field-start"
    } else if (t == "\"") {
      if (state %in% c("record", "field-start")) state <- "quoted" else if (state == "quote") {
        add("\"")
        state <- "quoted"
      } else add(t)
    } else if (state == "quote") {
      why(line, "',' expected after '\"'")
    } else {
      add(t)
      state <- "field"
    }
    if (newline) {
      # The line ends: a record ends with it unless a quoted field spans it.
      if (state == "crnl") {
        end()
        state <- "record"
      }
      line <- line + 1
    }
  }
  if (state == "quoted") why(line - (nzchar(text) && grepl("[\r\n]$", text)), "unexpected end of data")
  if (state != "record") {
    save()
    end()
  }
  records
}

action <- main(commandArgs(TRUE))
if (is.null(action)) {
  message(USAGE)
  quit(status = 2)
}
status <- tryCatch(
  {
    action()
    0
  },
  error = function(e) {
    message("stats-run: ", conditionMessage(e))
    1
  }
)
quit(status = status)
