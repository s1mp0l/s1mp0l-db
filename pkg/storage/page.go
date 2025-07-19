package storage

import (
	"encoding/binary"
	"fmt"
)

// PageSize is the size of a page in bytes (typically 4KB or 8KB)
const PageSize = 4096

// PageID is a unique identifier for a page
type PageID uint32

// PageType represents the type of page
type PageType uint16

const (
	// PageTypeInvalid represents an invalid page
	PageTypeInvalid PageType = iota
	// PageTypeHeader represents a file header page
	PageTypeHeader
	// PageTypeData represents a data page
	PageTypeData
	// PageTypeIndex represents an index page
	PageTypeIndex
	// PageTypeFree represents a free page
	PageTypeFree
)

// Page represents a data page in the database
// Databases store data in fixed-size pages
type Page struct {
	id   PageID
	data []byte
}

// NewPage creates a new page
func NewPage(id PageID) *Page {
	return &Page{
		id:   id,
		data: make([]byte, PageSize),
	}
}

// GetID returns the page ID
func (p *Page) GetID() PageID {
	return p.id
}

// GetData returns the page data
func (p *Page) GetData() []byte {
	return p.data
}

// GetPageType returns the page type (read from page header)
func (p *Page) GetPageType() PageType {
	if len(p.data) < 2 {
		return PageTypeInvalid
	}
	return PageType(binary.LittleEndian.Uint16(p.data[0:2]))
}

// SetPageType sets the page type
func (p *Page) SetPageType(pageType PageType) {
	if len(p.data) >= 2 {
		binary.LittleEndian.PutUint16(p.data[0:2], uint16(pageType))
	}
}

// String returns string representation of the page
func (p *Page) String() string {
	return fmt.Sprintf("Page{ID: %d, Type: %d, Size: %d}", 
		p.id, p.GetPageType(), len(p.data))
} 