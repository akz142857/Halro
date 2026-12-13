; Run with z3 usage-invariants.smt2. Expected: sat, unsat, sat, unsat,
; unsat, unsat, unsat, unsat, sat. Integer positions do not wrap.
(set-logic QF_LIA)

; Under applyMu, queued records are taken in order. A suffix arrival n
; during replay is dropped by the old second drain while lagging. The next
; live notification m can then move the head past the gap.
(declare-const h Int)
(declare-const n Int)
(declare-const m Int)
(assert (and (>= h 0) (= n (+ h 1)) (= m (+ n 1))))
(push)
(assert (and (> m h) (> m n)))
(check-sat)
(get-value (h n m))
(pop)

; Inductive step for an arbitrary live delivery d. Earlier or duplicate
; notifications leave the prefix intact. Only h+1 may extend it.
(declare-const d Int)
(declare-const lag Bool)
(declare-const accepted Bool)
(define-fun live () Bool (and (not lag) (> d h) (= d (+ h 1)) accepted))
(define-fun next () Int (ite live d h))
(push)
(assert (or (< next h) (> next (+ h 1)) (and (> next h) (not accepted))
            (and (> d n) (> next h))))
(check-sat)
(pop)

; One overflow: observer increments dropped at i and sets lagging at s.
; CatchUp samples the baseline before all these events. c is its clear,
; v its final counter validation. Distinct positions model atomic order.
(declare-const i Int)
(declare-const s Int)
(declare-const c Int)
(declare-const v Int)
(assert (and (> i 0) (< i s) (> c 0) (> v 0) (distinct i s c v)))
; Accepting the old baseline AND ending with the observer flag erased.
(define-fun lost () Bool (and (< v i) (< s c)))
(push)
(assert (and (< v c) lost))
(check-sat)
(get-value (v i s c))
(pop)
(push)
(assert (and (< c v) lost))
(check-sat)
(pop)

; C <= A holds at restore (C = A). A flush captures A while holding
; the aggregate lock. New events may arrive before its commit, but a second
; flush cannot interleave. A failed commit leaves C unchanged.
(declare-const committed Int)
(declare-const applied Int)
(declare-const arrivals Int)
(declare-const success Bool)
(assert (and (<= 0 committed) (<= committed applied) (>= arrivals 0)))
(define-fun applied2 () Int (+ applied arrivals))
(define-fun committed2 () Int (ite (and success (> applied committed)) applied committed))
(push)
(assert (or (< committed2 committed) (> committed2 applied2)
            (and (> arrivals 0) (= committed2 applied2))
            (and (not success) (< committed applied) (= committed2 applied2))))
(check-sat)
(pop)

; Conservation of a nonnegative additive column across detach/return.
; x persisted, y detached, z accepted concurrently. Assume checked sums fit.
(declare-const x Int)
(declare-const y Int)
(declare-const z Int)
(assert (and (>= x 0) (>= y 0) (>= z 0) (<= (+ x y z) 9223372036854775807)))
(define-fun stored () Int (ite success (+ x y) x))
(define-fun pending () Int (ite success z (+ y z)))
(push)
(assert (or (not (= (+ stored pending) (+ x y z))) (> pending 9223372036854775807)))
(check-sat)
(pop)

; Strict descending sequence index. On budget exhaustion resume below
; the last scanned key. On lookahead resume below the last RETURNED
; key. Any possible matching row is on exactly one side of that cut.
(declare-const before Int)
(declare-const scanned Int)
(declare-const returned Int)
(declare-const row Int)
(declare-const lookahead Bool)
(assert (and (> scanned 0) (<= scanned returned) (< returned before)
             (> row 0) (< row before) (=> lookahead (< scanned returned))))
; The lookahead is the next match immediately after the last returned one.
(assert (=> lookahead (or (>= row returned) (<= row scanned))))
(define-fun cursor () Int (ite lookahead returned scanned))
(define-fun in-page () Bool (ite lookahead (> row scanned) (>= row scanned)))
(push)
(assert (or (>= cursor before) (= in-page (< row cursor))))
(check-sat)
(pop)
; A sparse page may have no returned row. Every unexamined match survives.
(push)
(assert (and (not lookahead) (< row scanned) (not (< row cursor))))
(check-sat)
(pop)

; Time is not ordered by sequence. In seconds relative to the start, the
; newest key may be more than an hour early with a match still behind it.
(declare-const tNew Int)
(declare-const tOld Int)
(assert (and (< tNew (- 3600)) (>= tOld 0) (< tOld 60)))
(check-sat)
(get-value (tNew tOld))
