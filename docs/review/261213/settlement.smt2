; Run with z3 settlement.smt2. Four unsat answers.
; One accepted request and a distinguished fresh attempt, under the request
; lock. 'other' counts the other leases for this request. The invariant is
; that pending equals other plus the presence of the distinguished lease.
(set-logic QF_LIA)
(declare-const pending Int)
(declare-const other Int)
(declare-const started Bool)
(declare-const settled Bool)
(declare-const amount Int)
(declare-const paid Int)
(define-fun owned () Bool (not settled))
(assert (and (>= other 0) (= pending (+ other (ite owned 1 0)))))
(assert (and (>= paid 0) (>= amount 0)))
; No positive settlement before start. Both release and charge consume
; ownership. A duplicate submitted after local apply has no legal write.
(define-fun allowed ((live Bool)) Bool (and live (or started (= amount 0))))
(push)
(assert (allowed owned))
(define-fun nextOwned () Bool (and owned (not (allowed owned))))
(assert (or (and (> amount 0) (not started))
            (allowed nextOwned)
            (distinct (- pending 1) (+ other (ite nextOwned 1 0)))))
(check-sat)
(pop)

; A standalone final must see no leases. A final paired with a settlement
; follows it and may close only the last lease.
(push)
(declare-const pair Bool)
(assert (ite pair (and (allowed owned) (= pending 1)) (= pending 0)))
(assert (or (> other 0) (distinct (- pending (ite pair 1 0)) 0)))
(check-sat)
(pop)

; Pending reservations and fully paid attempts partition the effects of
; recovery. An attempt already paid has no reservation to consume.
(push)
(define-fun recovered ((initial Int) (live Bool)) Int
  (+ initial (ite (and live started) amount 0)))
(define-fun once () Int (recovered paid owned))
(assert (or (distinct (recovered once false) once)
            (and settled (distinct once paid))))
(check-sat)
(pop)

; holdSettlement. All terms are nonnegative. Local apply may move any
; subset of the held contributions into the live balance before this one.
(push)
(declare-const held Int)
(declare-const moved Int)
(define-fun limit () Int 9223372036854775807)
(assert (and (<= paid limit) (<= 0 held limit) (<= 0 moved held)))
(assert (<= amount (- limit paid held)))
(assert (or (< (- limit paid held) (- 9223372036854775808))
            (> (+ paid moved amount) limit)))
(check-sat)
(pop)
