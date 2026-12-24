package search

// Words is the language work of a search, done before any database sees a word: it splits a text into words, folds them, and gives the base
// forms of each. A driver takes it from its host, so that the library behind it, and the word lists it reads, are the host's choice.
//
// Two texts are compared by what this interface returns and by nothing else, so the answers of two drivers are the same when their Words
// are. Its methods are called from several goroutines at once.
type Words interface {
	// Version names the rules of the library. Another version is another build of the search.
	Version() string
	// Languages are the BCP 47 tags the library was opened with: the ones of the declaration.
	Languages() []string
	// Lists is the digest of the word lists the library was opened with, as Declaration.word_lists writes it; empty for none.
	Lists() string
	// Text gives the words of a text of a document, in their order. language is a hint for a text too short to tell, or empty.
	Text(text, language string) []Word
	// Query gives the words of a piece of a query, in their order, with the base forms they have in the languages given. languages is
	// never empty and holds only tags of Languages.
	Query(text string, languages []string) []Word
	// Forget empties whatever the library remembers of the words it has seen. Erase calls it.
	Forget()
}

// Word is one word of a text.
type Word struct {
	// Start and End say where the word is, in bytes of the text as it was given, whatever folding did to its length.
	Start, End int
	// Written is the word as it is written, folded: without case and accents. It is never empty and at most 400 bytes; a longer word is
	// known by its beginning. A phrase and the beginning of a word (pref*) are compared with this alone.
	Written string
	// Forms are the base forms of the word, each of at most 400 bytes and each once, at most 16. A base form carries its language
	// ("nl:kopen"), so that it never equals a written word or a form of another language. A word of a query finds a word of a text when
	// their written forms are equal or they share a base form. A library may give a word other forms in a query than in a text, so what
	// Text gave is only compared with what Query gave.
	Forms []string
}
