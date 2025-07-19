package storage

import (
	"fmt"
	"os"
)

// DiskManager manages database disk operations
// Responsible for reading/writing pages to file
type DiskManager struct {
	fileName string
	file     *os.File
	nextPageID PageID
}

// NewDiskManager creates a new disk manager
func NewDiskManager(fileName string) *DiskManager {
	return &DiskManager{
		fileName: fileName,
		nextPageID: 0,
	}
}

// Open opens the database file
func (dm *DiskManager) Open() error {
	// Check if file exists
	if _, err := os.Stat(dm.fileName); os.IsNotExist(err) {
		// File doesn't exist, create new one
		var createErr error
		dm.file, createErr = os.Create(dm.fileName)
		if createErr != nil {
			return fmt.Errorf("failed to create database file: %w", createErr)
		}
		fmt.Printf("Created new database file: %s\n", dm.fileName)
	} else {
		// File exists, open for read/write
		var openErr error
		dm.file, openErr = os.OpenFile(dm.fileName, os.O_RDWR, 0666)
		if openErr != nil {
			return fmt.Errorf("failed to open database file: %w", openErr)
		}
		fmt.Printf("Opened existing database file: %s\n", dm.fileName)
		
		// Calculate next available PageID
		if err := dm.calculateNextPageID(); err != nil {
			return fmt.Errorf("failed to calculate next PageID: %w", err)
		}
	}
	
	return nil
}

// Close closes the database file
func (dm *DiskManager) Close() error {
	if dm.file != nil {
		err := dm.file.Close()
		dm.file = nil
		return err
	}
	return nil
}

// ReadPage reads a page from disk
func (dm *DiskManager) ReadPage(pageID PageID, page *Page) error {
	if dm.file == nil {
		return fmt.Errorf("database file is not open")
	}
	
	offset := int64(pageID) * PageSize
	
	// Seek to the position in file
	_, err := dm.file.Seek(offset, 0)
	if err != nil {
		return fmt.Errorf("failed to seek to page %d: %w", pageID, err)
	}
	
	// Read page data
	bytesRead, err := dm.file.Read(page.data)
	if err != nil {
		return fmt.Errorf("failed to read page %d: %w", pageID, err)
	}
	
	if bytesRead != PageSize {
		return fmt.Errorf("read %d bytes instead of %d for page %d", 
			bytesRead, PageSize, pageID)
	}
	
	return nil
}

// WritePage writes a page to disk
func (dm *DiskManager) WritePage(pageID PageID, page *Page) error {
	if dm.file == nil {
		return fmt.Errorf("database file is not open")
	}
	
	offset := int64(pageID) * PageSize
	
	// Seek to the position in file
	_, err := dm.file.Seek(offset, 0)
	if err != nil {
		return fmt.Errorf("failed to seek to page %d: %w", pageID, err)
	}
	
	// Write page data
	bytesWritten, err := dm.file.Write(page.data)
	if err != nil {
		return fmt.Errorf("failed to write page %d: %w", pageID, err)
	}
	
	if bytesWritten != PageSize {
		return fmt.Errorf("wrote %d bytes instead of %d for page %d", 
			bytesWritten, PageSize, pageID)
	}
	
	// Sync data to disk
	return dm.file.Sync()
}

// AllocatePage allocates a new page and returns its ID
func (dm *DiskManager) AllocatePage() PageID {
	pageID := dm.nextPageID
	dm.nextPageID++
	return pageID
}

// GetNumPages returns the number of pages in the file
func (dm *DiskManager) GetNumPages() (int, error) {
	if dm.file == nil {
		return 0, fmt.Errorf("database file is not open")
	}
	
	info, err := dm.file.Stat()
	if err != nil {
		return 0, err
	}
	
	return int(info.Size() / PageSize), nil
}

// calculateNextPageID calculates the next available PageID
func (dm *DiskManager) calculateNextPageID() error {
	numPages, err := dm.GetNumPages()
	if err != nil {
		return err
	}
	
	dm.nextPageID = PageID(numPages)
	return nil
} 