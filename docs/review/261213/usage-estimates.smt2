; Run with z3 usage-estimates.smt2. Expect three unsat answers.
; A model of the arithmetic after semantic validation. Amounts are counts,
; all at most gateway.maxAccountableTokens. No tokenizer accuracy assumption.
(set-logic QF_LIA)
(define-fun valid ((x Int)) Bool (and (<= 0 x) (<= x 1000000000000)))
(define-fun positivePart ((x Int)) Int (ite (< x 0) 0 x))
(define-fun smaller ((a Int) (b Int)) Int (ite (< a b) a b))
(declare-const total Int)
(declare-const i Int)
(declare-const o Int)
(declare-const prompt Int)
(declare-const cap Int)
(assert (and (valid total) (valid i) (valid o) (valid prompt) (valid cap)))

; usageCounts. Given a reported side and a consistent total there is only
; one possible nonnegative value of the missing side.
(push)
(assert (>= total i))
(assert (or (not (valid (- total i)))
            (and (= total (+ i o)) (distinct o (- total i)))))
(check-sat)
(pop)

; usageEstimate. Both parent counters absent, positive remainder. i and o
; are lower bounds from reported subsets, prompt and cap are local estimates.
(push)
(assert (> total (+ i o)))
(define-fun remaining () Int (- total i o))
(define-fun eo () Int (smaller remaining (smaller (positivePart (- cap o))
                                               (positivePart (- total o prompt)))))
(define-fun ei () Int (- remaining eo))
(assert (or (not (valid ei)) (not (valid eo))
            (distinct (+ i ei o eo) total)
            (> eo (positivePart (- cap o)))
            (< (+ i ei) (smaller prompt (- total o)))))
(check-sat)
(pop)

; One missing side without a usable total. The estimate fills a gap only.
; A provider observation that exceeds the local limit survives unchanged.
(push)
(define-fun gap () Int (positivePart (- cap o)))
(assert (or (not (valid (+ gap o))) (< (+ gap o) cap)
            (and (>= o cap) (distinct gap 0))
            (and (< o cap) (distinct (+ o gap) cap))))
(check-sat)
(pop)
