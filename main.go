package main

import (
	"fmt"
	"log"
	"s1mp0l-db/pkg/storage"
)

// S1MP0LDB represents our database instance
type S1MP0LDB struct {
	name        string
	diskManager *storage.DiskManager
}

// NewDatabase creates a new database instance
func NewDatabase(name string, fileName string) *S1MP0LDB {
	return &S1MP0LDB{
		name:        name,
		diskManager: storage.NewDiskManager(fileName),
	}
}

// Start initializes and starts the database
func (db *S1MP0LDB) Start() error {
	fmt.Printf("Starting database: %s\n", db.name)
	
	// Open the database file
	if err := db.diskManager.Open(); err != nil {
		return fmt.Errorf("failed to open database file: %w", err)
	}
	
	return nil
}

// Stop shuts down the database
func (db *S1MP0LDB) Stop() error {
	fmt.Printf("Stopping database: %s\n", db.name)
	
	// Close the database file
	if err := db.diskManager.Close(); err != nil {
		return fmt.Errorf("failed to close database file: %w", err)
	}
	
	return nil
}

// TestBasicOperations tests basic page operations
func (db *S1MP0LDB) TestBasicOperations() error {
	fmt.Println("\n=== Testing Basic Operations ===")
	
	// Allocate a new page
	pageID := db.diskManager.AllocatePage()
	fmt.Printf("Allocated page with ID: %d\n", pageID)
	
	// Create a page and set its type
	page := storage.NewPage(pageID)
	page.SetPageType(storage.PageTypeData)
	
	// Write some test data
	testData := "Hello, World! This is test data in our database."
	copy(page.GetData()[8:], []byte(testData)) // Skip first 8 bytes for metadata
	
	fmt.Printf("Created page: %s\n", page.String())
	
	// Write page to disk
	if err := db.diskManager.WritePage(pageID, page); err != nil {
		return fmt.Errorf("failed to write page: %w", err)
	}
	fmt.Printf("Page written to disk\n")
	
	// Read page back from disk
	newPage := storage.NewPage(pageID)
	if err := db.diskManager.ReadPage(pageID, newPage); err != nil {
		return fmt.Errorf("failed to read page: %w", err)
	}
	
	fmt.Printf("Page read from disk: %s\n", newPage.String())
	
	// Verify data
	readData := string(newPage.GetData()[8:8+len(testData)])
	if readData == testData {
		fmt.Println("✅ Data successfully written and read!")
	} else {
		fmt.Printf("❌ Error: expected '%s', got '%s'\n", testData, readData)
	}
	
	// Show statistics
	numPages, err := db.diskManager.GetNumPages()
	if err != nil {
		return err
	}
	fmt.Printf("Total pages in file: %d\n", numPages)
	
	return nil
}

func main() {
	fmt.Println("=== S1MP0L Database ===")
	
	// Create database instance
	dbFileName := "s1mp0l.db"
	db := NewDatabase("s1mp0l-db", dbFileName)
	
	// Start the database
	if err := db.Start(); err != nil {
		log.Fatal("Database startup error:", err)
	}
	
	fmt.Println("Database successfully started!")
	
	// Test basic operations
	if err := db.TestBasicOperations(); err != nil {
		log.Fatal("Testing error:", err)
	}
	
	// Stop the database
	if err := db.Stop(); err != nil {
		log.Fatal("Database shutdown error:", err)
	}
	
	fmt.Println("Database successfully stopped!")
} 