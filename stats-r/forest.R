# A forest plot of a ratio as SVG, written by hand so its bytes depend only on its numbers,
# drawn as the stats library's forest.py draws it.
#
# The axis is logarithmic and labelled in the ratio. Each study is a row: its ratio and
# 95% interval, the square sized by its weight; a study not pooled is drawn grey and says
# so. The pool is the diamond below.

ROW <- 20
LABEL_WIDTH <- 200
PLOT_WIDTH <- 320
TEXT_WIDTH <- 220
TOP <- 40
WIDTH <- LABEL_WIDTH + PLOT_WIDTH + TEXT_WIDTH

# rows: a data frame of study, effect (the log ratio), variance (its variance) and weight
# (its percent, NA for a study not pooled). pooled: estimate, ci_lower and ci_upper on the log scale.
render <- function(rows, pooled, axis_label, pool_label) {
  half <- Z * sqrt(rows$variance)
  lo <- rows$effect - half
  hi <- rows$effect + half
  low <- min(0, pooled$ci_lower, lo)
  high <- max(0, pooled$ci_upper, hi)
  ticks <- axis_ticks(low, high)
  low <- min(low, ticks[1])
  high <- max(high, ticks[length(ticks)])
  x <- function(value) LABEL_WIDTH + PLOT_WIDTH * (value - low) / (high - low)

  max_weight <- max(rows$weight, na.rm = TRUE)
  pool_y <- TOP + ROW * (nrow(rows) + 1)
  axis_y <- pool_y + ROW
  height <- axis_y + 3 * ROW
  text_x <- LABEL_WIDTH + PLOT_WIDTH + 8
  out <- c(
    sprintf('<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" font-family="sans-serif" font-size="12">', WIDTH, height, WIDTH, height),
    sprintf('<rect width="%d" height="%d" fill="#ffffff"/>', WIDTH, height),
    sprintf('<text x="8" y="%d" font-weight="bold">Study</text>', TOP - 16),
    sprintf('<text x="%d" y="%d" font-weight="bold">Estimate [95%% CI]  Weight</text>', text_x, TOP - 16),
    sprintf('<line x1="%s" y1="%d" x2="%s" y2="%d" stroke="#888888" stroke-dasharray="3,3"/>', n(x(0)), TOP - 8, n(x(0)), axis_y)
  )
  for (i in seq_len(nrow(rows))) {
    y <- TOP + ROW * (i - 1) + ROW / 2
    weight <- rows$weight[i]
    pooled_row <- !is.na(weight)
    colour <- if (pooled_row) "#000000" else "#999999"
    out <- c(
      out,
      sprintf('<text x="8" y="%s" fill="%s">%s</text>', n(y + 4), colour, escape(rows$study[i])),
      sprintf('<line x1="%s" y1="%s" x2="%s" y2="%s" stroke="%s"/>', n(x(lo[i])), n(y), n(x(hi[i])), n(y), colour)
    )
    if (pooled_row) {
      side <- 4 + 8 * sqrt(weight / max_weight)
      out <- c(out, sprintf('<rect x="%s" y="%s" width="%s" height="%s" fill="%s"/>', n(x(rows$effect[i]) - side / 2), n(y - side / 2), n(side), n(side), colour))
      note <- sprintf("%.1f%%", weight)
    } else {
      out <- c(out, sprintf('<circle cx="%s" cy="%s" r="3" fill="none" stroke="%s"/>', n(x(rows$effect[i])), n(y), colour))
      note <- "not pooled"
    }
    out <- c(out, sprintf('<text x="%d" y="%s" fill="%s">%s  %s</text>', text_x, n(y + 4), colour, interval(rows$effect[i], lo[i], hi[i]), note))
  }
  py <- pool_y + ROW / 2
  out <- c(
    out,
    sprintf(
      '<polygon points="%s,%s %s,%s %s,%s %s,%s" fill="#000000"/>',
      n(x(pooled$ci_lower)), n(py), n(x(pooled$estimate)), n(py - 6), n(x(pooled$ci_upper)), n(py), n(x(pooled$estimate)), n(py + 6)
    ),
    sprintf('<text x="8" y="%s" font-weight="bold">%s</text>', n(py + 4), escape(pool_label)),
    sprintf('<text x="%d" y="%s" font-weight="bold">%s  100%%</text>', text_x, n(py + 4), interval(pooled$estimate, pooled$ci_lower, pooled$ci_upper)),
    sprintf('<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="#000000"/>', LABEL_WIDTH, axis_y, LABEL_WIDTH + PLOT_WIDTH, axis_y)
  )
  for (t in ticks) {
    out <- c(
      out,
      sprintf('<line x1="%s" y1="%d" x2="%s" y2="%d" stroke="#000000"/>', n(x(t)), axis_y, n(x(t)), axis_y + 5),
      sprintf('<text x="%s" y="%d" text-anchor="middle">%s</text>', n(x(t)), axis_y + 18, sprintf("%.3g", exp(t)))
    )
  }
  out <- c(
    out,
    sprintf('<text x="%.1f" y="%d" text-anchor="middle">%s</text>', LABEL_WIDTH + PLOT_WIDTH / 2, axis_y + 38, escape(axis_label)),
    "</svg>"
  )
  charToRaw(enc2utf8(paste0(paste(out, collapse = "\n"), "\n")))
}

# The logs of the ratios 1, 2 and 5 times a power of ten between the ratios at low and high, and one beyond each.
axis_ticks <- function(low, high) {
  k <- seq(floor(low / log(10)) - 1, ceiling(high / log(10)))
  logs <- log(as.vector(outer(c(1, 2, 5), 10^k)))
  c(utils::tail(logs[logs < low], 1), logs[logs >= low & logs <= high], utils::head(logs[logs > high], 1))
}

n <- function(value) sprintf("%.2f", value)

interval <- function(effect, lo, hi) sprintf("%.2f [%.2f, %.2f]", exp(effect), exp(lo), exp(hi))

escape <- function(s) gsub(">", "&gt;", gsub("<", "&lt;", gsub("&", "&amp;", s, fixed = TRUE), fixed = TRUE), fixed = TRUE)
