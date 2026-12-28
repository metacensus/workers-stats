# The plan: a JSON list of `metacensus.v1.AnalysisStep` in protojson form, decoded strictly.

STEP <- "[A-Za-z0-9][A-Za-z0-9_-]*"
# Python's \s, which takes U+001C to U+001F as well.
PAPER <- "[^/\\s\\x{1c}-\\x{1f}]+"

CALLS_FILE <- file.path(here, "calls.json")
# Each call's params, by its name.
CALLS <- local({
  items <- jsonlite::read_json(CALLS_FILE)$items
  setNames(lapply(items, function(item) item$params), vapply(items, function(item) item$call, ""))
})

refuse <- function(...) stop(sprintf(...), call. = FALSE)

full_match <- function(regex, x) grepl(paste0("(*UCP)\\A(?:", regex, ")\\z"), x, perl = TRUE)

# x as Python's repr writes a string: in single quotes, or in double quotes when it holds a single quote and no double
# quote; a backslash, the quote and \n \r \t escaped; a character repr shows as an escape (a control, a format, a
# separator other than the space, an unassigned or private-use one) as \xNN, \uNNNN or \UNNNNNNNN.
# A character PCRE and Python assign to different Unicode versions can differ.
q <- function(x) {
  vapply(enc2utf8(as.character(x)), function(s) {
    quote <- if (grepl("'", s, fixed = TRUE) && !grepl("\"", s, fixed = TRUE)) "\"" else "'"
    out <- vapply(utf8ToInt(s), function(c) {
      ch <- intToUtf8(c)
      if (ch == "\\" || ch == quote) paste0("\\", ch)
      else if (c == 10) "\\n"
      else if (c == 13) "\\r"
      else if (c == 9) "\\t"
      else if (c == 32 || (c > 32 && c != 127 && !grepl("^[\\p{C}\\p{Z}]$", ch, perl = TRUE))) ch
      else if (c < 256) sprintf("\\x%02x", c)
      else if (c < 65536) sprintf("\\u%04x", c)
      else sprintf("\\U%08x", c)
    }, "")
    paste0(quote, paste(out, collapse = ""), quote)
  }, "", USE.NAMES = FALSE)
}

shown <- function(x) if (is.null(x)) "null" else as.character(jsonlite::toJSON(x, auto_unbox = TRUE, digits = NA))

is_object <- function(x) is.list(x) && !is.null(names(x))
is_array <- function(x) is.list(x) && is.null(names(x))
is_string <- function(x) is.character(x) && length(x) == 1

# A not_poolable reason as AnalysisNotPoolable.Reason names it: fewer_than_two_studies is FewerThanTwoStudies.
reason_name <- function(reason) gsub("(^|_)([a-z])", "\\U\\2", reason, perl = TRUE)

# R refuses a NUL byte, which Python's csv reader accepts.
utf8_text <- function(bytes, refused) {
  from <- if (length(bytes) >= 3 && identical(bytes[1:3], as.raw(c(0xef, 0xbb, 0xbf)))) 4 else 1
  body <- bytes[seq.int(from, length.out = length(bytes) - from + 1)]
  if (any(body == as.raw(0))) refused(sprintf("a NUL byte at byte %d", from - 2 + which(body == as.raw(0))[1]))
  text <- rawToChar(body)
  if (!validUTF8(text)) refused(sprintf("not UTF-8 at byte %d", from - 2 + first_invalid(as.integer(body))))
  Encoding(text) <- "UTF-8"
  text
}

first_invalid <- function(b) {
  i <- 1
  while (i <= length(b)) {
    n <- if (b[i] < 0x80) 1 else if (b[i] >= 0xc2 && b[i] < 0xe0) 2 else if (b[i] >= 0xe0 && b[i] < 0xf0) 3 else if (b[i] >= 0xf0 && b[i] < 0xf5) 4 else 0
    if (n == 0 || i + n - 1 > length(b)) return(i)
    if (n > 1 && !validUTF8(rawToChar(as.raw(b[i:(i + n - 1)])))) return(i)
    i <- i + n
  }
  i
}

load_plan <- function(path) {
  name <- basename(path)
  bytes <- readBin(path, "raw", file.size(path))
  text <- utf8_text(bytes, function(why) refuse("plan %s is %s", name, why))
  value <- tryCatch(
    jsonlite::parse_json(text),
    error = function(e) refuse("plan %s is not JSON: %s", name, trimws(conditionMessage(e)))
  )
  unique_keys(value)
  parse_plan(value)
}

unique_keys <- function(value) {
  if (!is.list(value)) return(invisible())
  keys <- names(value)
  if (!is.null(keys) && anyDuplicated(keys)) refuse("plan: key %s repeats in an object", q(keys[anyDuplicated(keys)]))
  for (v in value) unique_keys(v)
}

parse_plan <- function(value) {
  if (!is_array(value) || length(value) == 0) refuse("plan: want a non-empty list of steps")
  steps <- list()
  calls <- character()
  pooled <- character()
  plots <- character()
  # marked[[source]]: the rows a not_poolable step marks, and the step; row "" is every row.
  marked <- list()
  for (i in seq_along(value)) {
    step <- parse_step(value[[i]], sprintf("plan[%d]", i - 1), calls)
    where <- sprintf("step %s", q(step$step))
    p <- step$params
    if (step$call == "not_poolable") {
      source <- p[["effect_sizes"]]
      row <- p[["row"]]
      if (source %in% pooled) refuse("%s: comes after a pool over %s", where, q(source))
      m <- marked[[source]]
      by <- if (is.null(m)) character() else if (nzchar(row)) m$steps[m$rows %in% c("", row)] else m$steps
      if (length(by)) refuse("%s: marks a row of %s that %s marks", where, q(source), q(by[1]))
      marked[[source]] <- list(rows = c(m$rows, row), steps = c(m$steps, step$step))
    } else if (step$call == "pool") {
      m <- marked[[p[["effect_sizes"]]]]
      if (!is.null(m) && "" %in% m$rows) {
        refuse("%s: pools %s, every row of which %s marks", where, q(p[["effect_sizes"]]), q(m$steps[m$rows == ""]))
      }
      pooled <- c(pooled, p[["effect_sizes"]])
    } else if (step$call == "forest_plot") {
      if (p[["file"]] %in% plots) refuse("%s: file %s is written by an earlier step", where, q(p[["file"]]))
      plots <- c(plots, p[["file"]])
    }
    calls[[step$step]] <- step$call
    steps[[i]] <- step
  }
  steps
}

parse_step <- function(raw, where, calls) {
  fields <- as_object(raw, where, c("step", "call", "params", "why"))
  key <- as_string(fields[["step"]], paste0(where, ".step"))
  if (!full_match(STEP, key)) refuse("%s.step: %s is not a key of the form %s", where, q(key), STEP)
  if (key %in% names(calls)) refuse("%s.step: %s repeats an earlier step's key", where, q(key))
  where <- sprintf("step %s", q(key))
  call <- as_string(fields[["call"]], paste0(where, ".call"))
  if (!call %in% names(CALLS)) refuse("%s: unknown call %s", where, q(call))
  why <- if ("why" %in% names(fields)) fields[["why"]] else ""
  if (!is_string(why)) refuse("%s.why: want a string", where)
  given <- if ("params" %in% names(fields)) fields[["params"]] else list()
  if (!is_array(given)) refuse("%s.params: want a list", where)
  values <- list()
  for (j in seq_along(given)) {
    f <- as_object(given[[j]], sprintf("%s.params[%d]", where, j - 1), c("name", "value"))
    name <- as_string(f[["name"]], sprintf("%s.params[%d].name", where, j - 1))
    value <- if ("value" %in% names(f)) f[["value"]] else ""
    if (!is_string(value)) refuse("%s: param %s: want a string, got %s", where, q(name), shown(value))
    if (name %in% names(values)) refuse("%s: param %s repeats", where, q(name))
    values[[name]] <- value
  }
  takes <- CALLS[[call]]
  order <- vapply(takes, function(p) p$name, "")
  for (name in names(values)) {
    if (!name %in% order) refuse("%s: unknown param %s for %s", where, q(name), call)
  }
  if (length(values) && !identical(names(values), order[order %in% names(values)])) {
    refuse("%s: params out of order; %s takes %s", where, call, paste(order, collapse = ", "))
  }
  if (call == "pool" && identical(values[["method"]], "fixed_effect") && "tau_squared" %in% names(values)) {
    refuse("%s: param 'tau_squared' is for random_effects alone", where)
  }
  params <- list()
  for (p in takes) {
    default <- if (isTRUE(p$required)) NULL else if (is.null(p$defaultValue)) "" else p$defaultValue
    value <- if (p$name %in% names(values)) values[[p$name]] else default
    if (is.null(value)) refuse("%s: missing param %s for %s", where, q(p$name), call)
    if (value == "" && identical(default, "")) {
      params[[p$name]] <- value
      next
    }
    why <- parse_value(p, value)
    if (!is.null(why)) refuse("%s: param %s: %s: %s", where, q(p$name), q(value), why)
    if (!is.null(p$refers) && !identical(unname(calls[value]), p$refers)) {
      refuse("%s: param %s: %s is no earlier %s step", where, q(p$name), q(value), p$refers)
    }
    params[[p$name]] <- value
  }
  list(step = key, call = call, params = params, why = why)
}

parse_value <- function(p, value) {
  values <- vapply(p$choices, function(c) c$value, "")
  if (length(values) && !value %in% values) return(paste("want one of", paste(values, collapse = ", ")))
  regex <- if (!is.null(p$refers)) STEP else p$pattern
  if (!is.null(regex) && !full_match(regex, value)) return(paste("want a value of the form", regex))
  NULL
}

as_object <- function(value, where, known) {
  if (!is_object(value)) refuse("%s: want an object, got %s", where, shown(value))
  for (key in names(value)) {
    if (!key %in% known) refuse("%s: unknown field %s", where, q(key))
  }
  value
}

as_string <- function(value, where) {
  if (!is_string(value) || !nzchar(value)) refuse("%s: want a non-empty string, got %s", where, shown(value))
  value
}
