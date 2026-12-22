package main

import (
	"math/rand/v2"
	"slices"
)

type GameStatus string

const (
	StatusWaiting  GameStatus = "waiting"  // room created, waiting for player 2
	StatusPlaying  GameStatus = "playing"
	StatusFinished GameStatus = "finished"
)

const (
	minRows = 4
	maxRows = 11
)

type GameState struct {
	Board         [][]bool   `json:"board"` // Board[row][i] is true while that stick is still there
	InnerCut      bool       `json:"innerCut"`
	TotalSticks   int        `json:"totalSticks"`
	CurrentPlayer int        `json:"currentPlayer"` // 0 or 1
	Status        GameStatus `json:"status"`
	Winner        int        `json:"winner"` // -1 if none
	Loser         int        `json:"loser"`  // -1 if none
	Players       [2]string  `json:"players"`
	RoomCode      string     `json:"roomCode"`
}

// Move removes Count adjacent sticks beginning at position Start.
type Move struct {
	RowIndex int `json:"rowIndex"`
	Start    int `json:"start"`
	Count    int `json:"count"`
}

func newBoard(rows int) ([][]bool, int) {
	board := make([][]bool, rows)
	for i := range board {
		board[i] = make([]bool, 2*i+1)
		for j := range board[i] {
			board[i][j] = true
		}
	}
	return board, rows * rows
}

func newGame(roomCode, p1Name string, rows int, innerCut bool) GameState {
	board, total := newBoard(min(max(rows, minRows), maxRows))
	return GameState{
		Board:       board,
		InnerCut:    innerCut,
		TotalSticks: total,
		Status:      StatusWaiting,
		Winner:      -1,
		Loser:       -1,
		Players:     [2]string{p1Name, ""},
		RoomCode:    roomCode,
	}
}

func pickFirst(firstPlayer int) int {
	if firstPlayer == 0 || firstPlayer == 1 {
		return firstPlayer
	}
	return rand.IntN(2)
}

func (g *GameState) applyMove(m Move) bool {
	if g.Status != StatusPlaying || m.RowIndex < 0 || m.RowIndex >= len(g.Board) {
		return false
	}
	row := g.Board[m.RowIndex]
	// Compared this way round so a huge Count cannot overflow.
	if m.Start < 0 || m.Start >= len(row) || m.Count < 1 || m.Count > len(row)-m.Start {
		return false
	}
	end := m.Start + m.Count
	if slices.Contains(row[m.Start:end], false) {
		return false
	}
	if !g.InnerCut && slices.Contains(row[:m.Start], true) && slices.Contains(row[end:], true) {
		return false
	}

	clear(row[m.Start:end])
	g.TotalSticks -= m.Count

	if g.TotalSticks == 0 {
		g.Loser = g.CurrentPlayer
		g.Winner = 1 - g.CurrentPlayer
		g.Status = StatusFinished
	} else {
		g.CurrentPlayer = 1 - g.CurrentPlayer
	}
	return true
}

func (g *GameState) reset(firstPlayer int) {
	g.Board, g.TotalSticks = newBoard(len(g.Board))
	g.Winner = -1
	g.Loser = -1
	g.Status = StatusPlaying
	g.CurrentPlayer = pickFirst(firstPlayer)
}
