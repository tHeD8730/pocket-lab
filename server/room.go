package main

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
)

// Message types client → server
const (
	MsgCreateRoom = "create_room"
	MsgJoinRoom   = "join_room"
	MsgMakeMove   = "make_move"
	MsgPlayAgain  = "play_again"
)

// Message types server → client
const (
	MsgRoomCreated = "room_created"
	MsgRoomJoined  = "room_joined"
	MsgGameState   = "game_state"
	MsgPlayerLeft  = "player_left"
	MsgError       = "error"
)

const maxPlayerName = 20

type InMessage struct {
	Type        string `json:"type"`
	RoomCode    string `json:"roomCode,omitempty"`
	PlayerName  string `json:"playerName,omitempty"`
	Move        *Move  `json:"move,omitempty"`
	FirstPlayer int    `json:"firstPlayer,omitempty"` // -1 = random
	Rows        int    `json:"rows,omitempty"`
	InnerCut    bool   `json:"innerCut,omitempty"`
}

type OutMessage struct {
	Type      string     `json:"type"`
	RoomCode  string     `json:"roomCode,omitempty"`
	State     *GameState `json:"state,omitempty"`
	Message   string     `json:"message,omitempty"`
	PlayerIdx int        `json:"playerIdx"` // which seat this client is (0 or 1)
}

type Room struct {
	code    string
	players [2]*Client
	game    GameState
}

func (r *Room) sendState() {
	for idx, p := range r.players {
		if p != nil {
			p.trySend(OutMessage{Type: MsgGameState, State: &r.game, PlayerIdx: idx})
		}
	}
}

// Hub owns all rooms. Every room mutation happens on the hub goroutine, so rooms need no locks.
type Hub struct {
	rooms      map[string]*Room
	unregister chan *Client
	incoming   chan clientMsg
	countReq   chan chan int
}

type clientMsg struct {
	client *Client
	data   []byte
}

func newHub() *Hub {
	return &Hub{
		rooms:      make(map[string]*Room),
		unregister: make(chan *Client, 32),
		incoming:   make(chan clientMsg, 256),
		countReq:   make(chan chan int, 4),
	}
}

func (h *Hub) roomCount() int {
	ch := make(chan int, 1)
	h.countReq <- ch
	return <-ch
}

func (h *Hub) run() {
	for {
		select {
		case c := <-h.unregister:
			h.leaveRoom(c)
		case msg := <-h.incoming:
			h.handleMessage(msg.client, msg.data)
		case ch := <-h.countReq:
			ch <- len(h.rooms)
		}
	}
}

func (h *Hub) generateCode() string {
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	for {
		b := make([]byte, 5)
		for i := range b {
			b[i] = letters[rand.IntN(len(letters))]
		}
		if _, exists := h.rooms[string(b)]; !exists {
			return string(b)
		}
	}
}

func (h *Hub) handleMessage(c *Client, data []byte) {
	var msg InMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		c.sendError("invalid message")
		return
	}
	switch msg.Type {
	case MsgCreateRoom:
		h.createRoom(c, msg.PlayerName, msg.Rows, msg.InnerCut)
	case MsgJoinRoom:
		h.joinRoom(c, msg.RoomCode, msg.PlayerName)
	case MsgMakeMove:
		h.makeMove(c, msg.Move)
	case MsgPlayAgain:
		h.playAgain(c, msg.FirstPlayer)
	}
}

func cleanPlayerName(name, fallback string) string {
	name = cleanText(name, maxPlayerName)
	if name == "" {
		return fallback
	}
	return name
}

func (h *Hub) createRoom(c *Client, name string, rows int, innerCut bool) {
	h.leaveRoom(c)
	name = cleanPlayerName(name, "Player 1")
	code := h.generateCode()
	room := &Room{code: code, game: newGame(code, name, rows, innerCut)}
	room.players[0] = c
	h.rooms[code] = room
	c.roomCode, c.playerIdx, c.name = code, 0, name

	c.trySend(OutMessage{Type: MsgRoomCreated, RoomCode: code, State: &room.game, PlayerIdx: 0})
}

func (h *Hub) joinRoom(c *Client, code, name string) {
	code = strings.ToUpper(strings.TrimSpace(code))
	name = cleanPlayerName(name, "Player 2")
	room, ok := h.rooms[code]
	if !ok || room.players[0] == nil {
		c.sendError("Room " + code + " not found")
		return
	}
	if room.players[0] == c {
		c.sendError("You can't join your own room")
		return
	}
	if room.players[1] != nil {
		c.sendError("Room is full")
		return
	}
	if c.roomCode != code {
		h.leaveRoom(c)
	}

	room.players[1] = c
	room.game.Players[1] = name
	c.roomCode, c.playerIdx, c.name = code, 1, name
	room.game.reset(-1)

	c.trySend(OutMessage{Type: MsgRoomJoined, RoomCode: code, State: &room.game, PlayerIdx: 1})
	room.players[0].trySend(OutMessage{Type: MsgGameState, State: &room.game, PlayerIdx: 0})
}

func (h *Hub) makeMove(c *Client, m *Move) {
	if m == nil {
		c.sendError("missing move")
		return
	}
	room, ok := h.rooms[c.roomCode]
	if !ok {
		c.sendError("not in a room")
		return
	}
	if room.players[0] == nil || room.players[1] == nil {
		c.sendError("waiting for opponent")
		return
	}
	if room.game.CurrentPlayer != c.playerIdx {
		c.sendError("not your turn")
		return
	}
	if !room.game.applyMove(*m) {
		c.sendError("invalid move")
		return
	}
	room.sendState()
}

func (h *Hub) playAgain(c *Client, firstPlayer int) {
	room, ok := h.rooms[c.roomCode]
	if !ok || room.game.Status != StatusFinished {
		return
	}
	room.game.reset(firstPlayer)
	room.sendState()
}

func (h *Hub) leaveRoom(c *Client) {
	if c.roomCode == "" {
		return
	}
	room, ok := h.rooms[c.roomCode]
	c.roomCode = ""
	if !ok || room.players[c.playerIdx] != c {
		return
	}
	room.players[c.playerIdx] = nil
	other := room.players[1-c.playerIdx]
	if other == nil {
		delete(h.rooms, room.code)
		return
	}
	room.game.Status = StatusWaiting
	other.trySend(OutMessage{Type: MsgPlayerLeft, Message: c.name + " left the game", PlayerIdx: other.playerIdx})
}
